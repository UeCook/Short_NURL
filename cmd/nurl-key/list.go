package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
)

func doList(domain, key string, insecure bool) error {
	return withAPIResponse(domain, key, http.MethodGet, "/headless/api/list", nil, insecure, func(resp *http.Response) error {
		if resp.StatusCode >= 400 {
			_, err := readAPIResponse(resp)
			return err
		}
		out := bufio.NewWriter(os.Stdout)
		return errors.Join(printList(out, resp.Body), out.Flush())
	})
}

func printList(out io.Writer, body io.Reader) error {
	const valueLimit = 2 << 20
	limit := responseSizeLimit(320 << 20)
	total := &io.LimitedReader{R: body, N: limit + 1}
	value := &io.LimitedReader{R: total, N: valueLimit}
	dec := json.NewDecoder(value)
	invalid := errors.New("列表响应结构无效：需要 permanent 和 temporary 数组")
	if opening, err := dec.Token(); err != nil || opening != json.Delim('{') {
		return invalid
	}
	seen := map[string]bool{}
	fmt.Fprintln(out, "短链列表")
	for {
		value.N = valueLimit
		if !dec.More() {
			break
		}
		raw, err := dec.Token()
		if err != nil {
			return invalid
		}
		name := raw.(string)
		if name != "permanent" && name != "temporary" {
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return invalid
			}
			continue
		}
		if seen[name] {
			return invalid
		}
		seen[name] = true
		if opening, err := dec.Token(); err != nil || opening != json.Delim('[') {
			return invalid
		}
		temporary := name == "temporary"
		label := "永久短链"
		if temporary {
			label = "临时短链"
		}
		fmt.Fprintln(out, label+"：")
		count := 0
		for {
			value.N = valueLimit
			if !dec.More() {
				break
			}
			var item map[string]any
			if err := dec.Decode(&item); err != nil || item == nil {
				if total.N == 0 {
					return fmt.Errorf("列表响应超过 %d 字节上限", limit)
				}
				return invalid
			}
			count++
			fmt.Fprintf(out, "  %d. %s  →  %s\n", count, str(item["id"]), str(item["url"]))
			fmt.Fprintf(out, "     %s\n", str(item["lurl"]))
			if temporary {
				fmt.Fprintf(out, "     过期：%s\n", str(item["exp"]))
			}
		}
		if closing, err := dec.Token(); err != nil || closing != json.Delim(']') {
			return invalid
		}
		fmt.Fprintf(out, "  共 %d 条\n\n", count)
	}
	if closing, err := dec.Token(); err != nil || closing != json.Delim('}') {
		return invalid
	}
	if _, err := dec.Token(); err != io.EOF || !seen["permanent"] || !seen["temporary"] {
		return invalid
	}
	if total.N == 0 {
		return fmt.Errorf("列表响应超过 %d 字节上限", limit)
	}
	return nil
}
