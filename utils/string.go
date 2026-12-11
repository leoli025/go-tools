package utils

import (
	"bytes"
	cryptorand "crypto/rand"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"time"
)

const (
	baseNameLen    = 21 // 8 位日期 + 13 位随机
	datePartLen    = 8  // YYMMDDHHMMSS(12 位十进制) 转 base36 后固定 8 位
	randomPartLen  = baseNameLen - datePartLen
	base36Alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
)

func init() {
	rand.New(rand.NewSource(time.Now().UnixNano()))
}

func RandAlphaNumber(length int) string {
	str := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	return RandAlphaNumberSrc(length, str)
}

func RandAlphaNumberSrc(length int, src string) string {
	if length <= 0 {
		return ""
	}
	var buf bytes.Buffer
	var index int
	var srcLen = len(src)
	for {
		if length == 0 {
			break
		}
		index = rand.Intn(srcLen)
		buf.WriteString(src[index : index+1])
		length--
	}
	return buf.String()
}

// GenerateBaseName 生成唯一基础文件名(不含前缀与扩展名)。
// 格式:8 位日期 base36 + 13 位随机 base36,共 21 位全小写。
// 日期取服务器本地时间的 YYMMDDHHMMSS,转 36 进制后左侧补 0 到 8 位。
func GenerateBaseName() (string, error) {
	datePart, err := DateBase36(time.Now())
	if err != nil {
		return "", err
	}
	randPart, err := RandomBase36(randomPartLen)
	if err != nil {
		return "", err
	}
	return datePart + randPart, nil
}

// DateBase36 将时间格式化为 YYMMDDHHMMSS,再转为固定 8 位 base36。
func DateBase36(t time.Time) (string, error) {
	date := t.Format("060102150405")
	n, err := strconv.ParseInt(date, 10, 64)
	if err != nil {
		return "", fmt.Errorf("parse date %s: %w", date, err)
	}
	s := strconv.FormatInt(n, 36)
	if len(s) > datePartLen {
		return "", fmt.Errorf("date base36 too long: %s", s)
	}
	if len(s) < datePartLen {
		s = strings.Repeat("0", datePartLen-len(s)) + s
	}
	return s, nil
}

// RandomBase36 使用 crypto/rand 生成 n 位 base36 随机串。
// 采用拒绝采样避免取模偏差,不依赖 math/rand 的全局种子。
func RandomBase36(n int) (string, error) {
	if n <= 0 {
		return "", nil
	}

	out := make([]byte, 0, n)
	buf := make([]byte, 32)
	for len(out) < n {
		if _, err := cryptorand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			// 252 = 36*7,丢弃 >=252 的字节,保证 0-35 均匀分布。
			if b >= 252 {
				continue
			}
			out = append(out, base36Alphabet[b%36])
			if len(out) == n {
				break
			}
		}
	}
	return string(out), nil
}
