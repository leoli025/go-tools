package main

// 结论：可以。aws cli 支持同账号/跨账号的「服务端复制」：数据不经过本机下载再上传，由 S3 内部完成拷贝。
//
// 等价的 aws cli 命令（本机当前未安装 aws cli，所以下面用 Go SDK 实现同样的效果）：
//
//	# 1) 整桶同步，保留 key 结构（只同步增量，可重复执行）
//	aws s3 sync s3://xxxx s3://new --region ap-southeast-1
//
//	# 2) 只复制旧桶的 test/ 目录，并去掉 test/ 前缀
//	#    对应：旧 URL /test/gift/x.png  ->  新 URL /gift/x.png
//	aws s3 cp s3://xxxx/test/ s3://new/ --recursive --region ap-southeast-1
//
// 本 demo 有两种模式：
//
//	模式一（默认，前缀迁移）：列举旧桶指定前缀的对象 -> 服务端 CopyObject 到新桶（去掉/替换前缀）->
//	  逐个 HeadObject 校验大小 -> 输出统计。默认只处理 3 个对象，便于先做小规模测试。
//
//	模式二（链接清单）：从文件（或标准输入）读取一批旧桶链接，逐个复制到新桶固定目录，
//	  目标 key = -dst-dir + 原文件名，例如：
//	    https://xxxx.s3.ap-southeast-1.amazonaws.com/test/gift/aws_driver_20240731170941_ZMg1ZSyJdkht_120.png
//	    -> s3://new/gift/aws_driver_20240731170941_ZMg1ZSyJdkht_120.png
//	  源桶固定取 dev.yaml 的 OldBucket；换桶时改配置分次执行即可。
//	  用法：go run ./aws_cli -urls-file urls.txt      （-urls-file - 表示从标准输入读取）
//
//	模式三（新桶内重命名）：清单里是新桶对象的链接（例如云加速域名），逐个把对象改名为
//	  utils.GenerateBaseName() 生成的名字，目录和扩展名保持不变。S3 没有 rename，实际是
//	  CopyObject 到新 key -> 校验大小 -> DeleteObject 旧 key。
//	  输出文件与 urls.txt 行序、行数一一对应：成功行写新链接，失败/未执行行保留原链接，
//	  可直接整列拷贝进数据表替换。默认输出到 rename_mapping.txt。
//	  用法：go run ./aws_cli -rename -urls-file urls.txt -dry-run
//
// 注意：CopyObject 单次最大 5GB，超过需要分片复制（大写 5GB 时本程序会直接报错跳过）；
// 跨账号复制如果需要新桶所有者拥有对象，可额外设置 ACL: bucket-owner-full-control。

import (
	"bufio"
	_ "embed"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"go-tools/utils"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"gopkg.in/yaml.v3"
)

// Config 对应 dev.yaml 中的配置
type Config struct {
	AccessId     string `yaml:"AccessId"`     // 访问密钥ID
	AccessSecret string `yaml:"AccessSecret"` // 访问密钥
	Region       string `yaml:"Region"`       // 区域
	OldBucket    string `yaml:"OldBucket"`    // 旧桶（源）
	NewBucket    string `yaml:"NewBucket"`    // 新桶（目标）
}

//go:embed config/dev.yaml
var configFile string

// CopyObject 单次复制的大小上限：5GB
const maxCopySize int64 = 5 * 1024 * 1024 * 1024

// 命令行参数
var (
	srcPrefix    = flag.String("src-prefix", "test/", "旧桶中要复制的 key 前缀")
	dstPrefix    = flag.String("dst-prefix", "", "新桶中的目标前缀（旧 key 去掉 src-prefix 后拼上该前缀）")
	limit        = flag.Int("limit", 3, "本次最多复制多少个对象，0 表示不限制")
	concurrency  = flag.Int("concurrency", 5, "并发复制数")
	dryRun       = flag.Bool("dry-run", false, "只打印 key 映射，不真正复制")
	skipExisting = flag.Bool("skip-existing", true, "新桶已存在且大小一致时跳过（方便重复执行）")

	// 模式二（链接清单）参数
	urlsFile = flag.String("urls-file", "", "链接模式：旧桶链接清单文件（每行一个链接，\"-\" 表示标准输入）；设置后走链接复制模式")
	dstDir   = flag.String("dst-dir", "gift/", "链接模式：新桶中的固定目录（目标 key = 该目录 + 原文件名）")

	// 模式三（新桶内重命名）参数
	renameMode = flag.Bool("rename", false, "重命名模式：把 -urls-file 中的新桶对象改名为 utils.GenerateBaseName() 生成的新名字（先复制再删除旧对象）")
	renameOut  = flag.String("rename-out", "rename_mapping.txt", "重命名模式：输出文件（每行一个新链接，行序与清单一致，失败行保留原链接）")
)

// object 旧桶中的一个对象
type object struct {
	Key  string
	Size int64
}

// copyResult 单个对象的复制结果
type copyResult struct {
	OldKey  string
	NewKey  string
	Size    int64
	Skipped bool
	Err     error
}

func main() {
	flag.Parse()

	cfg := loadConfig()
	if cfg.OldBucket == cfg.NewBucket && !*renameMode {
		log.Fatalf("旧桶和新桶相同（%s），无需复制", cfg.OldBucket)
	}

	// 初始化 S3 客户端
	sess, err := session.NewSession(&aws.Config{
		Region:      aws.String(cfg.Region),
		Credentials: credentials.NewStaticCredentials(cfg.AccessId, cfg.AccessSecret, ""),
	})
	if err != nil {
		log.Fatalf("创建 AWS Session 失败: %v", err)
	}
	client := s3.New(sess)

	// 指定 -urls-file 走「链接清单」模式，否则走「前缀迁移」模式
	if *renameMode {
		runRename(client, cfg)
		return
	}
	if *urlsFile != "" {
		runURLCopy(client, cfg)
		return
	}
	runPrefixCopy(client, cfg)
}

// runPrefixCopy 模式一：按前缀把旧桶目录整体迁移到新桶
func runPrefixCopy(client *s3.S3, cfg *Config) {
	log.Printf("复制方向: s3://%s/%s -> s3://%s/%s（区域 %s，dry-run=%v，limit=%d）",
		cfg.OldBucket, *srcPrefix, cfg.NewBucket, *dstPrefix, cfg.Region, *dryRun, *limit)

	// 1. 列举旧桶对象
	objs, err := listObjects(client, cfg.OldBucket, *srcPrefix, *limit)
	if err != nil {
		log.Fatalf("列举旧桶 s3://%s/%s 失败: %v", cfg.OldBucket, *srcPrefix, err)
	}
	if len(objs) == 0 {
		log.Printf("旧桶 s3://%s 中没有匹配前缀 %q 的对象，程序退出。", cfg.OldBucket, *srcPrefix)
		return
	}
	log.Printf("共找到 %d 个待复制对象。", len(objs))

	// 2. 复制（dry-run 只打印映射关系）
	start := time.Now()
	if *dryRun {
		for _, o := range objs {
			fmt.Printf("[dry-run] s3://%s/%s -> s3://%s/%s (%d bytes)\n",
				cfg.OldBucket, o.Key, cfg.NewBucket, targetKey(o.Key), o.Size)
		}
		log.Printf("dry-run 结束，未写入任何数据。")
		return
	}

	reportResults(copyConcurrently(client, cfg, objs), cfg, start)
}

// loadConfig 读取内置的 dev.yaml
func loadConfig() *Config {
	var cfg Config
	if err := yaml.Unmarshal([]byte(configFile), &cfg); err != nil {
		log.Fatalf("解析 dev.yaml 失败: %v", err)
	}
	if cfg.AccessId == "" || cfg.AccessSecret == "" || cfg.Region == "" || cfg.OldBucket == "" || cfg.NewBucket == "" {
		log.Fatalf("dev.yaml 配置不完整，需要 AccessId/AccessSecret/Region/OldBucket/NewBucket")
	}
	return &cfg
}

// targetKey 计算新桶中的对象 key：去掉旧前缀，拼上新前缀
func targetKey(oldKey string) string {
	rel := strings.TrimPrefix(oldKey, *srcPrefix)
	return path.Join(*dstPrefix, rel)
}

// listObjects 列举旧桶中匹配前缀的对象，limit<=0 表示不限制数量
func listObjects(client *s3.S3, bucket, prefix string, limit int) ([]object, error) {
	var objs []object
	err := client.ListObjectsV2Pages(&s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	}, func(page *s3.ListObjectsV2Output, lastPage bool) bool {
		for _, o := range page.Contents {
			if aws.StringValue(o.Key) == "" || strings.HasSuffix(aws.StringValue(o.Key), "/") {
				continue // 跳过目录占位对象
			}
			objs = append(objs, object{Key: aws.StringValue(o.Key), Size: aws.Int64Value(o.Size)})
			if limit > 0 && len(objs) >= limit {
				return false // 达到数量上限，停止分页
			}
		}
		return true
	})
	return objs, err
}

// copyConcurrently 并发复制对象
func copyConcurrently(client *s3.S3, cfg *Config, objs []object) []copyResult {
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, *concurrency)
	results := make([]copyResult, len(objs))

	for i, o := range objs {
		wg.Add(1)
		go func(idx int, obj object) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			newKey, skipped, err := copyOne(client, cfg, obj)
			results[idx] = copyResult{
				OldKey:  obj.Key,
				NewKey:  newKey,
				Size:    obj.Size,
				Skipped: skipped,
				Err:     err,
			}
		}(i, o)
	}

	wg.Wait()
	return results
}

// copyOne 按前缀规则计算目标 key 后调用 copyWithCheck
func copyOne(client *s3.S3, cfg *Config, o object) (newKey string, skipped bool, err error) {
	return copyWithCheck(client, cfg, o.Key, targetKey(o.Key), o.Size)
}

// copyWithCheck 服务端复制单对象（OldBucket/srcKey -> NewBucket/dstKey），并在复制后校验大小
func copyWithCheck(client *s3.S3, cfg *Config, srcKey, dstKey string, size int64) (newKey string, skipped bool, err error) {
	newKey = dstKey

	// 已存在且大小一致则跳过，保证可以重复执行
	if *skipExisting {
		head, headErr := client.HeadObject(&s3.HeadObjectInput{
			Bucket: aws.String(cfg.NewBucket),
			Key:    aws.String(newKey),
		})
		if headErr == nil {
			if aws.Int64Value(head.ContentLength) == size {
				return newKey, true, nil
			}
			log.Printf("警告: s3://%s/%s 已存在但大小不一致（旧 %d / 新 %d），将覆盖",
				cfg.NewBucket, newKey, size, aws.Int64Value(head.ContentLength))
		} else if !isNotFound(headErr) {
			return newKey, false, fmt.Errorf("检查目标对象失败: %w", headErr)
		}
	}

	if size > maxCopySize {
		return newKey, false, fmt.Errorf("对象大小 %.2fGB 超过 CopyObject 单次 5GB 上限，需改用分片复制（UploadPartCopy）",
			float64(size)/(1024*1024*1024))
	}

	// 关键：服务端复制，不下载到本地；CopySource 必须是 url 编码的 "bucket/key"
	_, err = client.CopyObject(&s3.CopyObjectInput{
		Bucket:            aws.String(cfg.NewBucket),
		Key:               aws.String(newKey),
		CopySource:        aws.String(url.PathEscape(cfg.OldBucket + "/" + srcKey)),
		MetadataDirective: aws.String(s3.MetadataDirectiveCopy), // 保留原 Content-Type 等元数据
	})
	if err != nil {
		return newKey, false, fmt.Errorf("CopyObject 失败: %w", err)
	}

	// 复制后校验大小，确认写入成功
	copied, err := client.HeadObject(&s3.HeadObjectInput{
		Bucket: aws.String(cfg.NewBucket),
		Key:    aws.String(newKey),
	})
	if err != nil {
		return newKey, false, fmt.Errorf("复制后校验失败: %w", err)
	}
	if aws.Int64Value(copied.ContentLength) != size {
		return newKey, false, fmt.Errorf("复制后大小不一致：期望 %d，实际 %d", size, aws.Int64Value(copied.ContentLength))
	}

	return newKey, false, nil
}

// reportResults 打印每个对象的复制结果并输出汇总
func reportResults(results []copyResult, cfg *Config, start time.Time) {
	var success, skipped, failed int
	for _, r := range results {
		switch {
		case r.Err != nil:
			failed++
			fmt.Printf("[失败] s3://%s/%s -> %s: %v\n", cfg.OldBucket, r.OldKey, r.NewKey, r.Err)
		case r.Skipped:
			skipped++
			fmt.Printf("[跳过] s3://%s/%s 已存在\n", cfg.NewBucket, r.NewKey)
		default:
			success++
			fmt.Printf("[成功] s3://%s/%s -> s3://%s/%s (%d bytes)\n",
				cfg.OldBucket, r.OldKey, cfg.NewBucket, r.NewKey, r.Size)
		}
	}

	log.Printf("复制结束：共 %d 个，成功 %d，跳过 %d，失败 %d，耗时 %s。",
		len(results), success, skipped, failed, time.Since(start).Round(time.Millisecond))
	if failed > 0 {
		log.Printf("存在失败对象，可调整参数后重复执行（已成功的对象会被 skip-existing 跳过）。")
	}
}

// isNotFound 判断错误是否为对象不存在
func isNotFound(err error) bool {
	if aerr, ok := err.(awserr.Error); ok {
		switch aerr.Code() {
		case s3.ErrCodeNoSuchKey, "NotFound":
			return true
		}
	}
	return false
}

// runURLCopy 模式二：按链接清单复制。每行一个旧桶链接（也兼容直接写 key），
// 目标 key = -dst-dir + 原文件名，例如 s3://new/gift/aws_driver_xxx_120.png
func runURLCopy(client *s3.S3, cfg *Config) {
	lines, err := readLines(*urlsFile)
	if err != nil {
		log.Fatalf("读取链接清单 %s 失败: %v", *urlsFile, err)
	}

	type task struct {
		srcKey string // 旧桶中的 key
		dstKey string // 新桶中的 key
	}
	var tasks []task
	seen := make(map[string]string) // dstKey -> srcKey，用于去重和冲突检测
	bad := 0

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		srcKey, err := parseOldKey(line, cfg.OldBucket)
		if err != nil {
			bad++
			fmt.Printf("[跳过] 无法解析: %q（%v）\n", line, err)
			continue
		}

		// 目标统一放到固定目录下，文件名保持不变
		dstKey := path.Join(*dstDir, path.Base(srcKey))
		if exist, ok := seen[dstKey]; ok {
			if exist != srcKey {
				fmt.Printf("[跳过] 目标 key 冲突: %s 同时来自 %q 和 %q\n", dstKey, exist, srcKey)
			}
			continue
		}
		seen[dstKey] = srcKey
		tasks = append(tasks, task{srcKey: srcKey, dstKey: dstKey})
	}

	log.Printf("链接复制: -> s3://%s/%s（有效 %d 个，无法解析 %d 个，dry-run=%v）",
		cfg.NewBucket, *dstDir, len(tasks), bad, *dryRun)

	if len(tasks) == 0 {
		log.Println("没有可复制的链接，程序退出。")
		return
	}
	if *limit > 0 && len(tasks) > *limit {
		tasks = tasks[:*limit]
		log.Printf("按 -limit %d 截断为前 %d 个。", *limit, len(tasks))
	}

	if *dryRun {
		for _, t := range tasks {
			fmt.Printf("[dry-run] s3://%s/%s -> s3://%s/%s\n", cfg.OldBucket, t.srcKey, cfg.NewBucket, t.dstKey)
		}
		log.Printf("dry-run 结束，未写入任何数据。")
		return
	}

	// 并发复制，结果按输入顺序保存
	start := time.Now()
	results := make([]copyResult, len(tasks))
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, *concurrency)
	for i, t := range tasks {
		wg.Add(1)
		go func(idx int, srcKey, dstKey string) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			size, skipped, err := copyByHead(client, cfg, srcKey, dstKey)
			results[idx] = copyResult{OldKey: srcKey, NewKey: dstKey, Size: size, Skipped: skipped, Err: err}
		}(i, t.srcKey, t.dstKey)
	}
	wg.Wait()

	reportResults(results, cfg, start)
}

// copyByHead 先 Head 源对象拿到大小（同时校验源对象是否存在），再服务端复制
func copyByHead(client *s3.S3, cfg *Config, srcKey, dstKey string) (size int64, skipped bool, err error) {
	head, err := client.HeadObject(&s3.HeadObjectInput{
		Bucket: aws.String(cfg.OldBucket),
		Key:    aws.String(srcKey),
	})
	if err != nil {
		return 0, false, fmt.Errorf("读取源对象失败: %w", err)
	}
	size = aws.Int64Value(head.ContentLength)

	_, skipped, err = copyWithCheck(client, cfg, srcKey, dstKey, size)
	return size, skipped, err
}

// parseOldKey 从旧桶链接中解析对象 key，兼容三种写法：
//
//	https://xxxx.s3.ap-southeast-1.amazonaws.com/test/gift/x.png       （virtual-hosted 风格）
//	https://s3.ap-southeast-1.amazonaws.com/xxxx/test/gift/x.png       （path 风格）
//	test/gift/x.png                                                    （直接写 key）
//
// 链接域名必须与 dev.yaml 的 OldBucket 一致；换桶时改配置分次执行。
func parseOldKey(line, oldBucket string) (string, error) {
	if !strings.HasPrefix(line, "http://") && !strings.HasPrefix(line, "https://") {
		key := strings.TrimPrefix(strings.TrimSpace(line), "/")
		if key == "" {
			return "", fmt.Errorf("key 为空")
		}
		return key, nil
	}

	u, err := url.Parse(line)
	if err != nil {
		return "", err
	}

	key := strings.TrimPrefix(u.Path, "/") // url.Parse 已完成 %XX 解码
	if strings.HasPrefix(u.Host, "s3") {
		// path 风格：第一段是桶名
		if strings.HasPrefix(key, oldBucket+"/") {
			key = strings.TrimPrefix(key, oldBucket+"/")
		}
	} else if !strings.HasPrefix(u.Host, oldBucket+".") {
		return "", fmt.Errorf("链接不属于旧桶 %s（host=%s），请修改 dev.yaml 的 OldBucket", oldBucket, u.Host)
	}

	if key == "" {
		return "", fmt.Errorf("链接中没有对象路径")
	}
	return key, nil
}

// readLines 读取清单文件的所有行；file 为 "-" 时从标准输入读取
func readLines(file string) ([]string, error) {
	f := os.Stdin
	if file != "-" {
		var err error
		f, err = os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
	}

	var lines []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

// renameResult 单个重命名结果，与清单中的每一行一一对应
type renameResult struct {
	Raw    string // 清单原始行，未改名时原样输出
	OldURL string // 改名前的完整链接
	NewURL string // 改名后的完整链接
	Done   bool   // 是否真正改名成功
	Err    error
}

// runRename 模式三：把清单里的新桶对象改名为 utils.GenerateBaseName() 生成的名字。
// 目录和扩展名保持不变；先复制、校验，再删除旧对象。
// 输出文件与 urls.txt 的行序、行数完全一致：成功的行写新链接，失败/未执行的行保留原链接，
// 可以直接整列拷贝进数据表替换。
func runRename(client *s3.S3, cfg *Config) {
	if *urlsFile == "" {
		log.Fatalf("重命名模式需要用 -urls-file 指定新桶链接清单")
	}

	lines, err := readLines(*urlsFile)
	if err != nil {
		log.Fatalf("读取链接清单 %s 失败: %v", *urlsFile, err)
	}

	type task struct {
		raw        string
		linkPrefix string // 链接前缀（scheme://host），裸 key 时为空
		oldKey     string // 新桶中现有的 key
		newKey     string // 重命名后的 key
		parseErr   error
	}
	var tasks []task
	seen := make(map[string]bool) // 生成的新 key 去重

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue // 空行和注释行不参与，也不写入输出
		}

		t := task{raw: line}
		oldKey, linkPrefix, err := parseLink(line)
		if err != nil {
			t.parseErr = err
		} else {
			baseName, genErr := utils.GenerateBaseName()
			if genErr != nil {
				t.parseErr = genErr
			} else {
				newKey := path.Join(path.Dir(oldKey), baseName+path.Ext(oldKey))
				if seen[newKey] {
					t.parseErr = fmt.Errorf("生成的新文件名重复: %s", newKey)
				} else {
					seen[newKey] = true
					t.linkPrefix, t.oldKey, t.newKey = linkPrefix, oldKey, newKey
				}
			}
		}
		tasks = append(tasks, t)
	}

	// 结果与清单行一一对应；-limit 只限制实际执行的数量，输出仍覆盖全部行
	results := make([]renameResult, len(tasks))
	var pending []int
	bad := 0
	for i, t := range tasks {
		results[i] = renameResult{Raw: t.raw}
		if t.parseErr != nil {
			bad++
			fmt.Printf("[跳过] %s（%v）\n", t.raw, t.parseErr)
			continue
		}
		if *limit > 0 && len(pending) >= *limit {
			continue
		}
		results[i].OldURL = joinLink(t.linkPrefix, t.oldKey)
		results[i].NewURL = joinLink(t.linkPrefix, t.newKey)
		pending = append(pending, i)
	}

	log.Printf("重命名: s3://%s，清单 %d 行，可执行 %d 个（无法解析 %d 个，dry-run=%v）",
		cfg.NewBucket, len(tasks), len(pending), bad, *dryRun)
	if len(pending) == 0 {
		log.Println("没有可重命名的对象，程序退出。")
		return
	}
	if *limit > 0 && len(pending) == *limit && len(pending) < len(tasks)-bad {
		log.Printf("按 -limit %d 只执行前 %d 个，其余行保留原链接。", *limit, len(pending))
	}

	if *dryRun {
		for _, i := range pending {
			fmt.Printf("[dry-run] %s -> %s\n", results[i].OldURL, results[i].NewURL)
		}
		log.Printf("dry-run 结束，未做任何改动。")
		return
	}

	// 并发重命名
	start := time.Now()
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, *concurrency)
	for _, i := range pending {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			err := renameOne(client, cfg, tasks[idx].oldKey, tasks[idx].newKey)
			results[idx].Done = err == nil
			results[idx].Err = err
		}(i)
	}
	wg.Wait()

	// 输出与清单一一对应的新链接文件
	if err := writeRenameMapping(*renameOut, results); err != nil {
		log.Fatalf("写入映射文件 %s 失败: %v", *renameOut, err)
	}

	var success, failed int
	for _, i := range pending {
		if results[i].Err != nil {
			failed++
			fmt.Printf("[失败] %s（%v），该行保留原链接\n", results[i].OldURL, results[i].Err)
			continue
		}
		success++
		fmt.Printf("[成功] %s -> %s\n", results[i].OldURL, results[i].NewURL)
	}

	log.Printf("重命名结束：执行 %d 个，成功 %d，失败 %d，耗时 %s，新链接已写入 %s（与清单行序一致）。",
		len(pending), success, failed, time.Since(start).Round(time.Millisecond), *renameOut)
}

// renameOne 在同一个桶内把 oldKey 改名为 newKey：复制 -> 校验大小 -> 删除旧对象
func renameOne(client *s3.S3, cfg *Config, oldKey, newKey string) error {
	head, err := client.HeadObject(&s3.HeadObjectInput{
		Bucket: aws.String(cfg.NewBucket),
		Key:    aws.String(oldKey),
	})
	if err != nil {
		return fmt.Errorf("读取源对象失败: %w", err)
	}
	size := aws.Int64Value(head.ContentLength)
	if size > maxCopySize {
		return fmt.Errorf("对象大小 %.2fGB 超过 CopyObject 单次 5GB 上限，需改用分片复制（UploadPartCopy）",
			float64(size)/(1024*1024*1024))
	}

	_, err = client.CopyObject(&s3.CopyObjectInput{
		Bucket:            aws.String(cfg.NewBucket),
		Key:               aws.String(newKey),
		CopySource:        aws.String(url.PathEscape(cfg.NewBucket + "/" + oldKey)),
		MetadataDirective: aws.String(s3.MetadataDirectiveCopy), // 保留 Content-Type 等元数据
	})
	if err != nil {
		return fmt.Errorf("CopyObject 失败: %w", err)
	}

	// 校验新对象写入成功后再删旧对象，任何一步失败都不会丢数据
	copied, err := client.HeadObject(&s3.HeadObjectInput{
		Bucket: aws.String(cfg.NewBucket),
		Key:    aws.String(newKey),
	})
	if err != nil {
		return fmt.Errorf("复制后校验失败: %w", err)
	}
	if aws.Int64Value(copied.ContentLength) != size {
		return fmt.Errorf("复制后大小不一致：期望 %d，实际 %d", size, aws.Int64Value(copied.ContentLength))
	}

	if _, err = client.DeleteObject(&s3.DeleteObjectInput{
		Bucket: aws.String(cfg.NewBucket),
		Key:    aws.String(oldKey),
	}); err != nil {
		return fmt.Errorf("已复制到新 key，但删除旧对象失败: %w", err)
	}

	return nil
}

// writeRenameMapping 输出与清单一一对应的链接文件：改名成功的行写新链接，
// 失败/未执行的行保留原链接，保证行序、行数与 urls.txt 一致，可直接整列替换。
func writeRenameMapping(file string, results []renameResult) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()

	writer := bufio.NewWriter(f)
	for _, r := range results {
		line := r.Raw
		if r.Done {
			line = r.NewURL
		}
		if _, err = fmt.Fprintln(writer, line); err != nil {
			return err
		}
	}
	return writer.Flush()
}

// parseLink 从链接中解析对象 key 和链接前缀（scheme://host），支持裸 key
func parseLink(line string) (key, linkPrefix string, err error) {
	if !strings.HasPrefix(line, "http://") && !strings.HasPrefix(line, "https://") {
		k := strings.TrimPrefix(strings.TrimSpace(line), "/")
		if k == "" {
			return "", "", fmt.Errorf("key 为空")
		}
		return k, "", nil
	}

	u, err := url.Parse(line)
	if err != nil {
		return "", "", err
	}
	key = strings.TrimPrefix(u.Path, "/") // url.Parse 已完成 %XX 解码
	if key == "" {
		return "", "", fmt.Errorf("链接中没有对象路径")
	}
	return key, u.Scheme + "://" + u.Host, nil
}

// joinLink 用链接前缀拼出完整链接；前缀为空时直接返回 key
func joinLink(linkPrefix, key string) string {
	if linkPrefix == "" {
		return key
	}
	return linkPrefix + "/" + key
}
