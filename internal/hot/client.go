// Package hot 实现 Go → OpenResty Lua 内部 API 客户端（/internal/*）。
//
// 契约见文档 02 第 8 节：LPA-Key 头、重试与退避、错误分类与补偿。
package hot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const maxInternalResponseBytes = 1 << 20

// Error 内部请求失败信息（仅用于日志与 last_error）。
type Error struct {
	Type     string // transport / http / content_type / json / response
	Message  string
	HTTPCode int
}

func (e *Error) String() string {
	if e == nil {
		return "未知错误"
	}
	return e.Message
}

// Error 实现 error 接口。
func (e *Error) Error() string { return e.String() }

// Client 内部 API 客户端。
type Client struct {
	host       string
	tokenPath  string
	timeout    time.Duration
	maxRetries int
	backoff    time.Duration
	http       *http.Client
	errorMu    sync.RWMutex
	lastError  *Error
}

// New 构造内部 API 客户端。
func New(host, tokenPath string, timeout time.Duration, maxRetries, backoffMS int) *Client {
	if maxRetries <= 0 {
		maxRetries = 3
	} else if maxRetries > 10 {
		maxRetries = 10
	}
	if backoffMS <= 0 {
		backoffMS = 100
	} else if backoffMS > 10000 {
		backoffMS = 10000
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	} else if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}
	// 显式指定 Transport：不读取 HTTP(S)_PROXY，避免 LPA-Key 被环境代理截获；
	// 连接超时与整体超时保持一致。
	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   timeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
	}
	return &Client{
		host:       strings.TrimRight(host, "/"),
		tokenPath:  tokenPath,
		timeout:    timeout,
		maxRetries: maxRetries,
		backoff:    time.Duration(backoffMS) * time.Millisecond,
		http: &http.Client{
			Timeout:   timeout,
			Transport: transport,
			// 内部 API 不返回重定向。绝不跟随，避免把 LPA-Key 转发给 3xx 指向的其他主机；
			// 返回原始响应，由 checkResponse 归类为 HTTP 3xx 错误。
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// LastError 返回最近一次内部请求的错误。
func (c *Client) LastError() *Error {
	c.errorMu.RLock()
	defer c.errorMu.RUnlock()
	return c.lastError
}

func (c *Client) setLastError(err *Error) {
	c.errorMu.Lock()
	c.lastError = err
	c.errorMu.Unlock()
}

// SetResult 内部接口返回的 JSON 对象。
type SetResult map[string]any

func (c *Client) readToken() string {
	if c.tokenPath == "" {
		return ""
	}
	raw, err := os.ReadFile(c.tokenPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (c *Client) buildHeaders(req *http.Request, contentType bool) {
	if contentType {
		req.Header.Set("Content-Type", "application/json")
	}
	if token := c.readToken(); token != "" {
		req.Header.Set("LPA-Key", token)
	}
}

// Set 写入热存储。
func (c *Client) Set(code, url string, ttl int, expStr string) (SetResult, error) {
	return c.set(context.Background(), code, url, ttl, expStr)
}

func (c *Client) set(ctx context.Context, code, url string, ttl int, expStr string) (SetResult, error) {
	return c.postContext(ctx, "/internal/set", map[string]any{
		"code":    code,
		"url":     url,
		"ttl":     ttl,
		"exp_str": expStr,
	})
}

// SetWithRetry 带重试地写入热存储。
func (c *Client) SetWithRetry(code, url string, ttl int, expStr string) bool {
	return c.SetWithRetryErr(code, url, ttl, expStr) == nil
}

// SetWithRetryErr 返回当前操作的最终错误，供调用方准确记录故障。
func (c *Client) SetWithRetryErr(code, url string, ttl int, expStr string) error {
	return c.SetWithRetryContext(context.Background(), code, url, ttl, expStr)
}

func (c *Client) retryDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 6 {
		attempt = 6
	}
	delay := c.backoff * (1 << uint(attempt))
	if delay > 30*time.Second {
		return 30 * time.Second
	}
	return delay
}

func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var he *Error
	if errors.As(err, &he) && he.Type == "http" {
		if he.HTTPCode >= 400 && he.HTTPCode < 500 &&
			he.HTTPCode != http.StatusRequestTimeout && he.HTTPCode != http.StatusTooManyRequests {
			return false
		}
	}
	return true
}

// SetWithRetryContext 在上下文取消时停止内部请求和重试等待。
func (c *Client) SetWithRetryContext(ctx context.Context, code, url string, ttl int, expStr string) error {
	return c.retry(ctx, func() error {
		_, err := c.set(ctx, code, url, ttl, expStr)
		return err
	})
}

func (c *Client) retry(ctx context.Context, attempt func() error) error {
	var lastErr error
	for i := 0; i < c.maxRetries; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = attempt()
		if lastErr == nil {
			return nil
		}
		if !isRetryable(lastErr) {
			return lastErr
		}
		if i < c.maxRetries-1 {
			timer := time.NewTimer(c.retryDelay(i))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return lastErr
}

// Delete 删除热存储条目。
func (c *Client) Delete(code, typ string) (SetResult, error) {
	return c.delete(context.Background(), code, typ)
}

func (c *Client) delete(ctx context.Context, code, typ string) (SetResult, error) {
	params := map[string]any{"code": code}
	if typ != "" {
		params["type"] = typ
	}
	return c.postContext(ctx, "/internal/delete", params)
}

// DeleteWithRetryContext 在上下文取消时停止请求和重试等待。
func (c *Client) DeleteWithRetryContext(ctx context.Context, code, typ string) bool {
	return c.retry(ctx, func() error {
		_, err := c.delete(ctx, code, typ)
		return err
	}) == nil
}

// BeginMutation 标记短码进入提交阶段。
func (c *Client) BeginMutation(code string) bool {
	return c.BeginMutationContext(context.Background(), code)
}

// BeginMutationContext 标记短码进入提交阶段，允许取消内部请求。
func (c *Client) BeginMutationContext(ctx context.Context, code string) bool {
	_, err := c.postContext(ctx, "/internal/mutation", map[string]any{"code": code, "action": "begin"})
	return err == nil
}

// CheckCreate 检查 Lua 创建协议是否就绪，不写热记录或短码标记。
func (c *Client) CheckCreate(ctx context.Context) error {
	_, err := c.postContext(ctx, "/internal/mutation", map[string]any{"action": "check"})
	return err
}

// EndMutationContext 将标记切换为宽限期。发送失败时，原标记仍会按 TTL 到期。
func (c *Client) EndMutationContext(ctx context.Context, code string) {
	if _, err := c.postContext(ctx, "/internal/mutation", map[string]any{"code": code, "action": "end"}); err != nil {
		slog.Warn("[hot] mutation 宽限标记未确认", "code", code, "err", err)
	}
}

// Stat 读取热存储计数。
func (c *Client) Stat() (permCount, tempCount any, ok bool) {
	permCount, tempCount, _, ok = c.StatWithCapacity()
	return
}

// StatWithCapacity 同时读取热存储容量是否不足。
func (c *Client) StatWithCapacity() (permCount, tempCount any, degraded, ok bool) {
	c.setLastError(nil)
	req, err := http.NewRequest(http.MethodGet, c.host+"/internal/stat", nil)
	if err != nil {
		c.setLastError(&Error{Type: "transport", Message: "内部请求构建失败"})
		return nil, nil, false, false
	}
	c.buildHeaders(req, false)

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	req = req.WithContext(ctx)

	resp, err := c.http.Do(req)
	if err != nil {
		c.setLastError(&Error{Type: "transport", Message: "cURL 错误：" + err.Error()})
		return nil, nil, false, false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxInternalResponseBytes+1))
	if err != nil {
		c.setLastError(&Error{Type: "transport", Message: "响应读取失败：" + err.Error(), HTTPCode: resp.StatusCode})
		return nil, nil, false, false
	}
	if len(body) > maxInternalResponseBytes {
		c.setLastError(&Error{Type: "response", Message: "内部响应体超过大小上限", HTTPCode: resp.StatusCode})
		return nil, nil, false, false
	}

	if err := c.checkResponse(resp, body); err != nil {
		c.setLastError(err)
		return nil, nil, false, false
	}
	var d map[string]any
	if err := json.Unmarshal(body, &d); err != nil {
		c.setLastError(&Error{Type: "json", Message: "响应 JSON 解析失败：" + err.Error(), HTTPCode: resp.StatusCode})
		return nil, nil, false, false
	}
	p, hasP := d["perm_count"]
	t, hasT := d["temp_count"]
	if !hasP || !hasT || p == nil || t == nil {
		c.setLastError(&Error{Type: "response", Message: "内部统计响应结构无效", HTTPCode: resp.StatusCode})
		return nil, nil, false, false
	}
	degraded, _ = d["capacity_degraded"].(bool)
	return p, t, degraded, true
}

func (c *Client) postContext(ctx context.Context, path string, params map[string]any) (SetResult, error) {
	c.setLastError(nil)
	payload, err := json.Marshal(params)
	if err != nil {
		c.setLastError(&Error{Type: "json", Message: "内部请求编码失败"})
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.host+path, bytes.NewReader(payload))
	if err != nil {
		c.setLastError(&Error{Type: "transport", Message: "内部请求构建失败"})
		return nil, err
	}
	c.buildHeaders(req, true)

	resp, err := c.http.Do(req)
	if err != nil {
		c.setLastError(&Error{Type: "transport", Message: "cURL 错误：" + err.Error()})
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxInternalResponseBytes+1))
	if err != nil {
		herr := &Error{Type: "transport", Message: "响应读取失败：" + err.Error(), HTTPCode: resp.StatusCode}
		c.setLastError(herr)
		return nil, herr
	}
	if len(body) > maxInternalResponseBytes {
		herr := &Error{Type: "response", Message: "内部响应体超过大小上限", HTTPCode: resp.StatusCode}
		c.setLastError(herr)
		return nil, herr
	}

	if err := c.checkResponse(resp, body); err != nil {
		c.setLastError(err)
		return nil, err
	}
	var d map[string]any
	if err := json.Unmarshal(body, &d); err != nil {
		c.setLastError(&Error{Type: "json", Message: "响应 JSON 解析失败：" + err.Error(), HTTPCode: resp.StatusCode})
		return nil, err
	}
	if ok, _ := d["ok"].(bool); !ok {
		c.setLastError(&Error{Type: "response", Message: "内部接口未确认操作成功", HTTPCode: resp.StatusCode})
		return nil, fmt.Errorf("内部接口未确认操作成功")
	}
	return d, nil
}

func (c *Client) checkResponse(resp *http.Response, body []byte) *Error {
	if len(bytes.TrimSpace(body)) == 0 {
		return &Error{Type: "http", Message: fmt.Sprintf("HTTP %d", resp.StatusCode), HTTPCode: resp.StatusCode}
	}
	if resp.StatusCode != 200 {
		reason := ""
		if resp.StatusCode == 403 {
			reason = "（IP 不在 allow 列表）"
		} else if resp.StatusCode == 500 {
			reason = "（OpenResty 内部错误）"
		}
		return &Error{Type: "http", Message: fmt.Sprintf("HTTP %d%s", resp.StatusCode, reason), HTTPCode: resp.StatusCode}
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "application/json") {
		return &Error{Type: "content_type", Message: "非 JSON 响应：" + ct, HTTPCode: resp.StatusCode}
	}
	if !json.Valid(body) {
		return &Error{Type: "json", Message: "响应 JSON 解析失败：invalid json", HTTPCode: resp.StatusCode}
	}
	return nil
}
