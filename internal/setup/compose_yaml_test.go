package setup

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// parseYAMLDocument 解析生成文件使用的 YAML 子集：嵌套映射、块序列与流式序列。
// 标量支持双引号字符串（JSON 转义）、单引号字符串与裸标量。
func parseYAMLDocument(text string) (map[string]any, error) {
	var lines []yamlLine
	for number, raw := range strings.Split(text, "\n") {
		trimmed := strings.TrimRight(raw, " \t\r")
		if strings.TrimSpace(trimmed) == "" || strings.HasPrefix(strings.TrimSpace(trimmed), "#") {
			continue
		}
		indent := len(trimmed) - len(strings.TrimLeft(trimmed, " "))
		if strings.Contains(trimmed, "\t") {
			return nil, fmt.Errorf("第 %d 行包含制表符", number+1)
		}
		lines = append(lines, yamlLine{indent: indent, text: strings.TrimSpace(trimmed), number: number + 1})
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("空文档")
	}
	parser := &yamlParser{lines: lines}
	value, err := parser.parseBlock(lines[0].indent)
	if err != nil {
		return nil, err
	}
	if parser.pos != len(lines) {
		return nil, fmt.Errorf("第 %d 行存在多余内容", lines[parser.pos].number)
	}
	result, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("根节点必须是映射")
	}
	return result, nil
}

type yamlLine struct {
	indent int
	text   string
	number int
}

type yamlParser struct {
	lines []yamlLine
	pos   int
}

func (parser *yamlParser) parseBlock(indent int) (any, error) {
	if parser.pos >= len(parser.lines) {
		return nil, fmt.Errorf("意外的文档结尾")
	}
	if strings.HasPrefix(parser.lines[parser.pos].text, "- ") || parser.lines[parser.pos].text == "-" {
		return parser.parseSequence(indent)
	}
	return parser.parseMapping(indent)
}

func (parser *yamlParser) parseMapping(indent int) (map[string]any, error) {
	result := map[string]any{}
	for parser.pos < len(parser.lines) {
		line := parser.lines[parser.pos]
		if line.indent < indent {
			break
		}
		if line.indent > indent {
			return nil, fmt.Errorf("第 %d 行缩进无效", line.number)
		}
		key, rest, found := strings.Cut(line.text, ":")
		if !found || key == "" || strings.HasPrefix(key, "- ") {
			return nil, fmt.Errorf("第 %d 行不是映射项：%s", line.number, line.text)
		}
		key = strings.TrimSpace(key)
		rest = strings.TrimSpace(rest)
		parser.pos++
		if rest != "" {
			value, err := parseYAMLScalar(rest, line.number)
			if err != nil {
				return nil, err
			}
			result[key] = value
			continue
		}
		if parser.pos < len(parser.lines) && parser.lines[parser.pos].indent > indent {
			value, err := parser.parseBlock(parser.lines[parser.pos].indent)
			if err != nil {
				return nil, err
			}
			result[key] = value
			continue
		}
		result[key] = nil
	}
	return result, nil
}

func (parser *yamlParser) parseSequence(indent int) ([]any, error) {
	var result []any
	for parser.pos < len(parser.lines) {
		line := parser.lines[parser.pos]
		if line.indent < indent {
			break
		}
		if line.indent > indent || !strings.HasPrefix(line.text, "- ") && line.text != "-" {
			return nil, fmt.Errorf("第 %d 行不是序列项", line.number)
		}
		item := strings.TrimSpace(strings.TrimPrefix(line.text, "-"))
		parser.pos++
		if item == "" {
			if parser.pos >= len(parser.lines) || parser.lines[parser.pos].indent <= indent {
				return nil, fmt.Errorf("第 %d 行的序列项缺少内容", line.number)
			}
			value, err := parser.parseBlock(parser.lines[parser.pos].indent)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
			continue
		}
		if key, rest, found := strings.Cut(item, ":"); found && !strings.HasPrefix(item, `"`) && !strings.HasPrefix(item, "'") {
			entry := map[string]any{}
			itemIndent := indent + 2
			rest = strings.TrimSpace(rest)
			if rest != "" {
				value, err := parseYAMLScalar(rest, line.number)
				if err != nil {
					return nil, err
				}
				entry[strings.TrimSpace(key)] = value
			} else {
				entry[strings.TrimSpace(key)] = nil
			}
			for parser.pos < len(parser.lines) && parser.lines[parser.pos].indent == itemIndent &&
				!strings.HasPrefix(parser.lines[parser.pos].text, "- ") {
				next := parser.lines[parser.pos]
				nextKey, nextRest, nextFound := strings.Cut(next.text, ":")
				if !nextFound {
					return nil, fmt.Errorf("第 %d 行不是映射项：%s", next.number, next.text)
				}
				parser.pos++
				nextRest = strings.TrimSpace(nextRest)
				if nextRest == "" {
					entry[strings.TrimSpace(nextKey)] = nil
					continue
				}
				value, err := parseYAMLScalar(nextRest, next.number)
				if err != nil {
					return nil, err
				}
				entry[strings.TrimSpace(nextKey)] = value
			}
			result = append(result, entry)
			continue
		}
		value, err := parseYAMLScalar(item, line.number)
		if err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, nil
}

func parseYAMLScalar(text string, number int) (any, error) {
	if strings.HasPrefix(text, "[") {
		if !strings.HasSuffix(text, "]") {
			return nil, fmt.Errorf("第 %d 行的流式序列未闭合", number)
		}
		inner := strings.TrimSpace(text[1 : len(text)-1])
		if inner == "" {
			return []any{}, nil
		}
		var result []any
		for _, part := range strings.Split(inner, ",") {
			value, err := parseYAMLScalar(strings.TrimSpace(part), number)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		return result, nil
	}
	if strings.HasPrefix(text, `"`) {
		if len(text) < 2 || !strings.HasSuffix(text, `"`) {
			return nil, fmt.Errorf("第 %d 行的双引号字符串未闭合：%s", number, text)
		}
		var value string
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			return nil, fmt.Errorf("第 %d 行的字符串无效：%w", number, err)
		}
		return value, nil
	}
	if strings.HasPrefix(text, "'") {
		if len(text) < 2 || !strings.HasSuffix(text, "'") {
			return nil, fmt.Errorf("第 %d 行的单引号字符串未闭合", number)
		}
		return strings.ReplaceAll(text[1:len(text)-1], "''", "'"), nil
	}
	if strings.ContainsAny(text, "{}[],&*#?|<>=!%@`\"'") || strings.Contains(text, ": ") || strings.HasSuffix(text, ":") {
		return nil, fmt.Errorf("第 %d 行的裸标量包含保留字符：%s", number, text)
	}
	switch text {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null", "~":
		return nil, nil
	}
	if value, err := strconv.Atoi(text); err == nil {
		return value, nil
	}
	return text, nil
}
