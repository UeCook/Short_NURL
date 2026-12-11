package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// MaxDataBytes 对应 Lua 的每文件冷存储上限。
const MaxDataBytes = 160 << 20

const maxDataEntries = 60000

func decodeData(r io.Reader, path string) (Data, error) {
	limited := &io.LimitedReader{R: r, N: MaxDataBytes + 1}
	dec := json.NewDecoder(limited)
	data, err := decodeEnvelope(dec)
	if limited.N == 0 {
		return nil, fmt.Errorf("数据文件超过 %d 字节: %s", MaxDataBytes, path)
	}
	if err != nil {
		return nil, fmt.Errorf("数据文件 JSON 损坏: %s: %w", path, err)
	}
	return data, nil
}

func decodeEnvelope(dec *json.Decoder) (Data, error) {
	if root, err := dec.Token(); err != nil || root != json.Delim('{') {
		return nil, errors.New("expected object")
	}
	var data Data
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key == "d" {
			data, err = decodeEntries(dec)
		} else {
			var ignored json.RawMessage
			err = dec.Decode(&ignored)
		}
		if err != nil {
			return nil, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	if data == nil {
		return nil, errors.New("missing d")
	}
	return data, nil
}

// PHP 的空库可以是 []，旧数组中的记录沿用从零开始的数字键。
func decodeEntries(dec *json.Decoder) (Data, error) {
	kind, err := dec.Token()
	if err != nil || (kind != json.Delim('{') && kind != json.Delim('[')) {
		return nil, errors.New("expected d object or array")
	}
	data := Data{}
	for i := 0; dec.More(); i++ {
		if i >= maxDataEntries {
			return nil, fmt.Errorf("记录超过 %d 条", maxDataEntries)
		}
		var key string
		if kind == json.Delim('{') {
			rawKey, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key = rawKey.(string)
		} else {
			key = strconv.Itoa(i)
		}
		var item any
		if err := dec.Decode(&item); err != nil {
			return nil, err
		}
		data[key] = item
	}
	_, err = dec.Token()
	return data, err
}

// encodeEnvelope 保留缩进与短码顺序，每次只编码一个条目。
func encodeEnvelope(w io.Writer, value envelope) error {
	if len(value.D) > maxDataEntries {
		return fmt.Errorf("记录超过 %d 条", maxDataEntries)
	}
	out := bufio.NewWriter(w)
	if _, err := fmt.Fprintf(out, "{\n    \"v\": %d,\n    \"at\": %q,\n    \"d\": {", value.V, value.At); err != nil {
		return err
	}
	var row bytes.Buffer
	enc := json.NewEncoder(&row)
	enc.SetEscapeHTML(false)
	enc.SetIndent("        ", "    ")
	for i, code := range SortedCodes(value.D) {
		if i > 0 {
			if err := out.WriteByte(','); err != nil {
				return err
			}
		}
		key, err := EncodeCompact(code)
		if err != nil {
			return err
		}
		row.Reset()
		if err := enc.Encode(value.D[code]); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "\n        %s: %s", key, bytes.TrimSuffix(row.Bytes(), []byte("\n"))); err != nil {
			return err
		}
	}
	if len(value.D) > 0 {
		if _, err := out.WriteString("\n    "); err != nil {
			return err
		}
	}
	if _, err := out.WriteString("}\n}"); err != nil {
		return err
	}
	return out.Flush()
}
