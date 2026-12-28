package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

// 中文名统一规则：保存前去除首尾空白；留空由调用方回退登录名；非空按
// Unicode 码点限制 1–32 个字符，并禁止换行/控制字符。
const (
	maxChineseNameRunes  = 32
	chineseNameRuleError = "中文名需为 1–32 个字符，请勿包含换行或控制字符，请修改后重试"
)

func normalizeChineseName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", nil
	}
	if utf8.RuneCountInString(name) > maxChineseNameRunes {
		return "", errors.New(chineseNameRuleError)
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return "", errors.New(chineseNameRuleError)
		}
	}
	return name, nil
}

// decodeProfileJSON 严格解析单个 JSON 对象：限制请求体大小并拒绝未知字段。
func decodeProfileJSON(c *gin.Context, dst any) error {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request body must contain a single JSON object")
		}
		return err
	}
	return nil
}
