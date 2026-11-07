package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"cc-team-go/internal/config"
)

// sender is one delivery channel.
type sender struct {
	name string
	send func(ctx context.Context, client *http.Client, msg message) error
}

// channels builds the sender list from a settings snapshot. Channels without
// configuration are omitted; SMTP is added when a host and recipient exist.
func (n *Notifier) channels(c config.NotifierConfig) []sender {
	var out []sender
	if v := strings.TrimSpace(c.FeishuWebhook); v != "" {
		out = append(out, sender{"feishu", func(ctx context.Context, cl *http.Client, m message) error {
			return postJSON(ctx, cl, v, map[string]any{
				"msg_type": "text",
				"content":  map[string]string{"text": m.body()},
			})
		}})
	}
	if v := strings.TrimSpace(c.DingtalkWebhook); v != "" {
		out = append(out, sender{"dingtalk", func(ctx context.Context, cl *http.Client, m message) error {
			return postJSON(ctx, cl, v, map[string]any{
				"msgtype": "text",
				"text":    map[string]string{"content": m.body()},
			})
		}})
	}
	if v := strings.TrimSpace(c.WecomWebhook); v != "" {
		out = append(out, sender{"wecom", func(ctx context.Context, cl *http.Client, m message) error {
			// WeCom caps the text payload at 2048 bytes; truncate the body by runes.
			return postJSON(ctx, cl, v, map[string]any{
				"msgtype": "text",
				"text":    map[string]string{"content": truncate(m.body(), 2000)},
			})
		}})
	}
	if v := strings.TrimSpace(c.ServerchanSendKey); v != "" {
		out = append(out, sender{"serverchan", func(ctx context.Context, cl *http.Client, m message) error {
			return postServerChan(ctx, cl, v, m)
		}})
	}
	if strings.TrimSpace(c.BarkServer) != "" || strings.TrimSpace(c.BarkDeviceKey) != "" {
		server := strings.TrimSpace(c.BarkServer)
		if server == "" {
			server = "https://api.day.app"
		}
		device := strings.TrimSpace(c.BarkDeviceKey)
		if device != "" {
			out = append(out, sender{"bark", func(ctx context.Context, cl *http.Client, m message) error {
				return getBark(ctx, cl, server, device, m)
			}})
		}
	}
	if s, ok := smtpSender(c); ok {
		out = append(out, s)
	}
	return out
}

// postJSON POSTs payload and maps provider-specific error codes to errors.
func postJSON(ctx context.Context, client *http.Client, endpoint string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(respBody), 200))
	}
	// Feishu: {"code":0}; DingTalk/WeCom: {"errcode":0}.
	var envelope struct {
		Code    *int   `json:"code"`
		ErrCode *int   `json:"errcode"`
		Msg     string `json:"msg"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(respBody, &envelope); err == nil {
		if envelope.Code != nil && *envelope.Code != 0 {
			return fmt.Errorf("provider code %d: %s", *envelope.Code, envelope.Msg)
		}
		if envelope.ErrCode != nil && *envelope.ErrCode != 0 {
			return fmt.Errorf("provider errcode %d: %s", *envelope.ErrCode, envelope.ErrMsg)
		}
	}
	return nil
}

// postServerChan sends via https://sctapi.ftqq.com/<key>.send.
func postServerChan(ctx context.Context, client *http.Client, key string, m message) error {
	endpoint := "https://sctapi.ftqq.com/" + url.PathEscape(key) + ".send"
	form := url.Values{}
	form.Set("title", truncate(m.title, 32))
	form.Set("desp", m.body())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(respBody), 200))
	}
	var envelope struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(respBody, &envelope); err == nil && envelope.Code != 0 {
		return fmt.Errorf("provider code %d: %s", envelope.Code, envelope.Message)
	}
	return nil
}

// getBark delivers through a Bark server: GET <server>/<device>/<title>/<body>.
func getBark(ctx context.Context, client *http.Client, server, device string, m message) error {
	base := strings.TrimRight(server, "/")
	endpoint := base + "/" + url.PathEscape(device) + "/" + url.PathEscape(truncate(m.title, 64)) + "/" + url.PathEscape(m.body())
	if m.url != "" {
		endpoint += "?url=" + url.QueryEscape(m.url)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("get: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(respBody), 200))
	}
	var envelope struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(respBody, &envelope); err == nil && envelope.Code != 0 && envelope.Code != 200 {
		return fmt.Errorf("provider code %d: %s", envelope.Code, envelope.Message)
	}
	return nil
}
