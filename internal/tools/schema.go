package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/google/jsonschema-go/jsonschema"
)

// SchemaFromToolInfo 把 Eino ToolInfo 的 ParamsOneOf 转为 google/jsonschema-go 的 Schema。
// ParamsOneOf 为空时返回宽松的 object schema;对带 minLength>=1 或 required 的字段按 JSON Schema 保留约束。
func SchemaFromToolInfo(info *schema.ToolInfo) (*jsonschema.Schema, error) {
	if info == nil || info.ParamsOneOf == nil {
		return &jsonschema.Schema{Type: "object"}, nil
	}
	einoSchema, err := info.ParamsOneOf.ToJSONSchema()
	if err != nil {
		return nil, fmt.Errorf("提取工具 JSON Schema 失败: %w", err)
	}
	if einoSchema == nil {
		return &jsonschema.Schema{Type: "object"}, nil
	}
	raw, err := json.Marshal(einoSchema)
	if err != nil {
		return nil, fmt.Errorf("序列化工具 JSON Schema 失败: %w", err)
	}
	var js jsonschema.Schema
	if err := json.Unmarshal(raw, &js); err != nil {
		return nil, fmt.Errorf("解析工具 JSON Schema 失败: %w", err)
	}
	if js.Type == "" && len(js.Properties) > 0 {
		js.Type = "object"
	}
	return &js, nil
}

// ValidateArgs 按 JSON Schema 统一校验模型传入的参数 JSON 字符串。
// 返回值区分两类错误:
//   - validationErr 非空: 模型填的参数不合法(缺必填/类型错/枚举越界/空字符串/尾随垃圾),按「校验拦下」回灌模型;
//   - schemaErr 非空: 工具自身的 JSON Schema 畸形(如外部 MCP Server 给的坏 $ref/坏类型),按「失败」回灌。
func ValidateArgs(js *jsonschema.Schema, rawArgs string) (validationErr string, schemaErr error) {
	argsMap, parseErr := parseArgsObject(rawArgs)
	if parseErr != nil {
		return parseErr.Error(), nil
	}
	if js == nil {
		return "", nil
	}

	resolved, err := js.Resolve(nil)
	if err != nil {
		return "", fmt.Errorf("schema 解析异常: %w", err)
	}
	if err := resolved.Validate(argsMap); err != nil {
		return humanizeSchemaError(err), nil
	}
	// 对必填字符串字段额外拦截纯空白(模型常传 "" 或 "  " 绕过 required 仅检查键存在)。
	if blankErr := checkRequiredNonBlankStrings(js, argsMap); blankErr != "" {
		return blankErr, nil
	}
	return "", nil
}

// parseArgsObject 把模型给出的参数 JSON 解析为 map[string]any,并校验无尾随垃圾。
// 注意: 绝不使用 dec.UseNumber()——google/jsonschema-go@v0.4.3 会把底层为 string 的 json.Number
// 误判为 JSON "string" 类型,从而导致 integer/number 字段恒失败且 string 字段误放行数字。
func parseArgsObject(rawArgs string) (map[string]any, error) {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, errors.New("参数不是合法的 JSON 格式")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("参数不是合法的 JSON 格式(存在多余内容)")
	}
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("参数必须是 JSON 对象")
	}
	return obj, nil
}

func checkRequiredNonBlankStrings(js *jsonschema.Schema, args map[string]any) string {
	if js == nil || len(js.Required) == 0 || len(js.Properties) == 0 {
		return ""
	}
	for _, reqField := range js.Required {
		prop := js.Properties[reqField]
		if prop == nil || prop.Type != "string" {
			continue
		}
		if v, ok := args[reqField].(string); ok && strings.TrimSpace(v) == "" {
			return fmt.Sprintf("字段 %s 不能为空", reqField)
		}
	}
	return ""
}

func humanizeSchemaError(err error) string {
	msg := strings.TrimSpace(err.Error())
	msg = strings.TrimPrefix(msg, "validating root: ")
	msg = strings.TrimPrefix(msg, "validating <anonymous schema>: ")
	return msg
}

// marshalUnescapedJSON 序列化 JSON 且关闭 HTML 转义,保证中文和符号原样可读。
func marshalUnescapedJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
