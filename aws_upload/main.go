package main

import (
	"bufio"
	"fmt"
	"go-tools/aws_upload/config"
	"go-tools/utils"
	"log"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
)

// Config 保存程序的所有配置
type Config struct {
	Bucket      string   // S3 存储桶名称
	Region      string   // AWS 区域
	S3Prefix    string   // S3 上的路径前缀（如 "pro/props"）
	AllowedExt  []string // 允许上传的文件后缀（如 []string{".jpg", ".png"}）
	OutputFile  string   // 输出映射关系的文件路径
	Concurrency int      // 并发上传数
	MaxDepth    int      // 扫描的最大子目录层级（不含当前目录本身）
	MaxFiles    int      // 扫描的最大文件总数，达到上限后停止扫描
}

// UploadResult 保存单个文件的上传结果
type UploadResult struct {
	LocalPath string // 本地文件绝对路径
	URL       string // 上传后的云端 URL
	Error     error  // 上传过程中的错误
}

// 默认配置
var defaultConfig = Config{
	Bucket:      "",                                                         // 存储桶
	Region:      "",                                                         // 区域
	S3Prefix:    "pro/props",                                                // S3 路径前缀
	AllowedExt:  []string{".jpg", ".jpeg", ".png", ".gif", ".svga", ".mp4"}, // 默认图片后缀
	OutputFile:  "upload_mapping.txt",                                       // 输出映射文件（已存在时追加写入）
	Concurrency: 5,                                                          // 同时上传 5 个文件
	MaxDepth:    3,                                                          // 最多扫描 3 级子目录
	MaxFiles:    100,                                                        // 最多扫描 100 个文件，防止误扫整个磁盘
}

func main() {
	cfg := defaultConfig
	awsConf := config.NewConfig()
	cfg.Bucket = awsConf.Bucket
	cfg.Region = awsConf.Region
	cfg.S3Prefix = awsConf.S3Prefix

	// 1. 以程序执行时所在目录作为扫描根目录，输出文件也保存在该目录
	workDir, err := os.Getwd()
	if err != nil {
		log.Fatalf("获取当前执行目录失败: %v", err)
	}

	// 2. 读取已存在的映射文件，已上传成功的文件不再重复上传（失败记录仍会重试）
	uploaded, err := loadUploadedPaths(cfg.OutputFile)
	if err != nil {
		log.Fatalf("读取映射文件失败: %v", err)
	}
	if len(uploaded) > 0 {
		log.Printf("映射文件 %s 中已有 %d 条上传成功记录。", cfg.OutputFile, len(uploaded))
	}

	log.Printf("开始扫描目录: %s（最大子目录层级: %d，最大文件数: %d）", workDir, cfg.MaxDepth, cfg.MaxFiles)

	// 3. 遍历目录，获取所有符合条件且未上传过的文件
	files, skipped, err := walkDir(workDir, cfg.AllowedExt, cfg.MaxDepth, cfg.MaxFiles, uploaded)
	if err != nil {
		log.Fatalf("扫描目录失败: %v", err)
	}
	if skipped > 0 {
		log.Printf("已跳过 %d 个上传成功的文件。", skipped)
	}
	if len(files) == 0 {
		log.Println("未找到任何需要上传的文件，程序退出。")
		return
	}
	log.Printf("共找到 %d 个待上传文件。", len(files))

	// 4. 初始化 AWS Session
	sess, err := session.NewSession(&aws.Config{
		Region:      aws.String(cfg.Region),
		Credentials: credentials.NewStaticCredentials(awsConf.AccessId, awsConf.AccessSecret, ""),
	})
	if err != nil {
		log.Fatalf("创建 AWS Session 失败: %v", err)
	}
	s3Client := s3.New(sess)

	// 5. 并发上传所有文件
	results := uploadFilesConcurrently(s3Client, files, cfg)

	// 6. 将本次结果追加写入映射文件
	err = appendResultsToFile(results, cfg.OutputFile)
	if err != nil {
		log.Fatalf("写入结果文件失败: %v", err)
	}

	log.Printf("处理完成！本次处理 %d 个文件，成功 %d 个，失败 %d 个，跳过已上传 %d 个。映射关系已追加至: %s",
		len(results), countSuccess(results), countFailure(results), skipped, cfg.OutputFile)
}

// loadUploadedPaths 读取已存在的映射文件，返回其中上传成功的本地文件路径集合
// 失败记录不加入集合，以便下次执行时重试
func loadUploadedPaths(outputFile string) (map[string]bool, error) {
	uploaded := make(map[string]bool)

	file, err := os.Open(outputFile)
	if err != nil {
		if os.IsNotExist(err) {
			return uploaded, nil // 首次执行，没有历史映射文件
		}
		return uploaded, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// 映射文件格式: 本地路径\t\t云端URL 或 [上传失败] 错误信息
		parts := strings.SplitN(line, "\t\t", 2)
		if len(parts) != 2 {
			continue
		}
		localPath := strings.TrimSpace(parts[0])
		result := strings.TrimSpace(parts[1])
		if localPath == "" || result == "" || strings.HasPrefix(result, "[上传失败]") {
			continue
		}
		uploaded[normalizePath(localPath)] = true
	}
	if err := scanner.Err(); err != nil {
		return uploaded, err
	}
	return uploaded, nil
}

// normalizePath 归一化本地路径，用于匹配历史映射记录（Windows 路径大小写不敏感）
func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, `\\?\`)
	return strings.ToLower(filepath.Clean(p))
}

// walkDir 遍历目录，返回未上传过且符合后缀过滤条件的文件绝对路径列表，以及因此跳过的文件数
// maxDepth 限制子目录层级（0 表示只扫描 root 本身）；maxFiles 限制收集的文件总数
func walkDir(root string, allowedExts []string, maxDepth int, maxFiles int, uploaded map[string]bool) ([]string, int, error) {
	var files []string
	skipped := 0
	extMap := make(map[string]bool)
	for _, ext := range allowedExts {
		extMap[strings.ToLower(ext)] = true
	}

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			log.Printf("警告: 访问路径 %s 出错: %v", path, err)
			return nil // 跳过有问题的文件/目录
		}

		// 计算相对 root 的层级数，root 自身为 0
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			log.Printf("警告: 获取路径 %s 相对路径失败: %v", path, relErr)
			return nil
		}
		depth := 0
		if rel != "." {
			depth = len(strings.Split(filepath.ToSlash(rel), "/"))
		}

		if info.IsDir() {
			if depth > maxDepth {
				return filepath.SkipDir // 超出最大子目录层级，不再深入
			}
			return nil // 跳过目录本身
		}
		if depth-1 > maxDepth {
			return nil // 文件所在子目录层级超限
		}

		ext := strings.ToLower(filepath.Ext(path))
		if !extMap[ext] {
			return nil
		}
		absPath, err := filepath.Abs(path)
		if err != nil {
			log.Printf("警告: 获取文件 %s 绝对路径失败: %v", path, err)
			return nil
		}

		// 已上传成功过的文件不再重复上传
		if uploaded[normalizePath(absPath)] {
			skipped++
			return nil
		}

		files = append(files, absPath)

		if maxFiles > 0 && len(files) >= maxFiles {
			log.Printf("警告: 已达到最大文件数限制 %d，停止扫描。", maxFiles)
			return filepath.SkipAll
		}
		return nil
	})

	return files, skipped, err
}

// generateS3Key 生成带时间戳和随机字符串的 S3 对象键
func generateS3Key(originalFilename string, prefix string) (string, error) {
	ext := filepath.Ext(originalFilename)
	baseName, err := utils.GenerateBaseName()
	if err != nil {
		return "", err
	}
	newFilename := fmt.Sprintf("%s%s", baseName, ext)
	return path.Join(prefix, newFilename), nil
}

// uploadFileToS3 上传单个文件到 S3，返回上传后的 URL 或错误
func uploadFileToS3(client *s3.S3, localPath string, bucket string, s3Prefix string) (string, error) {
	file, err := os.Open(localPath)
	if err != nil {
		return "", fmt.Errorf("打开文件失败: %w", err)
	}
	defer file.Close()

	// 生成 S3 对象键
	baseName := filepath.Base(localPath)
	s3Key, err := generateS3Key(baseName, s3Prefix)
	if err != nil {
		return "", fmt.Errorf("生成 S3 键失败: %w", err)
	}

	// 尝试自动检测 Content-Type
	contentType := mime.TypeByExtension(filepath.Ext(localPath))
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// 准备上传输入
	input := &s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(s3Key),
		Body:        file,
		ContentType: aws.String(contentType),
	}

	// 执行上传
	_, err = client.PutObject(input)
	if err != nil {
		return "", fmt.Errorf("上传到 S3 失败: %w", err)
	}

	// 拼接云端 URL (注意: 如果存储桶是私有访问，此URL需要签名才能访问)
	url := fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", bucket, *client.Config.Region, s3Key)
	return url, nil
}

// uploadFilesConcurrently 并发上传多个文件
func uploadFilesConcurrently(client *s3.S3, files []string, cfg Config) []UploadResult {
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, cfg.Concurrency)
	results := make([]UploadResult, len(files))

	for i, v := range files {
		wg.Add(1)
		go func(idx int, localPath string) {
			defer wg.Done()
			semaphore <- struct{}{} // 获取信号量

			log.Printf("正在上传: %s", localPath)
			url, err := uploadFileToS3(client, localPath, cfg.Bucket, cfg.S3Prefix)
			results[idx] = UploadResult{
				LocalPath: localPath,
				URL:       url,
				Error:     err,
			}
			if err != nil {
				log.Printf("上传失败: %s, 错误: %v", localPath, err)
			} else {
				log.Printf("上传成功: %s -> %s", localPath, url)
			}

			<-semaphore // 释放信号量
		}(i, v)
	}

	wg.Wait()
	return results
}

// appendResultsToFile 将上传结果追加到映射文件，格式: 本地路径\t\t云端URL (失败则记录错误)
func appendResultsToFile(results []UploadResult, outputFile string) error {
	file, err := os.OpenFile(outputFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return err
	}

	writer := bufio.NewWriter(file)
	// 仅在文件为空（首次执行）时写入表头，避免重复追加
	if info.Size() == 0 {
		_, err = writer.WriteString("# 本地文件路径\t\t云端URL / 错误信息\n")
		if err != nil {
			return err
		}
	}

	for _, res := range results {
		var line string
		if res.Error != nil {
			line = fmt.Sprintf("%s\t\t[上传失败] %s\n", res.LocalPath, res.Error.Error())
		} else {
			line = fmt.Sprintf("%s\t\t%s\n", res.LocalPath, res.URL)
		}
		_, err = writer.WriteString(line)
		if err != nil {
			return err
		}
	}

	return writer.Flush()
}

// countSuccess 统计成功上传的数量
func countSuccess(results []UploadResult) int {
	count := 0
	for _, res := range results {
		if res.Error == nil {
			count++
		}
	}
	return count
}

// countFailure 统计失败的数量
func countFailure(results []UploadResult) int {
	return len(results) - countSuccess(results)
}
