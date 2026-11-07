package visionbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// describeImage asks the helper model for a description of one base64 image.
func (s *Service) describeImage(ctx context.Context, p *config.Profile, key, protocol, model string, img imageRef, timeout time.Duration) (string, error) {
	endpoint, host, err := helperEndpoint(p, protocol)
	if err != nil {
		return "", err
	}
	healthKey := host + "|" + model
	if until, ok := s.cooldown(healthKey); ok {
		return "", fmt.Errorf("辅助模型 %s 连续失败，冷却中（还剩 %ds）", model, int(time.Until(until).Seconds()))
	}
	body := buildHelperBody(protocol, model, img.b64, img.mediaType)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	if u, err := url.Parse(endpoint); err == nil {
		req.Host = u.Host
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		reason := fmt.Sprintf("辅助模型连接失败：%v", err)
		s.noteFailure(healthKey, reason)
		return "", fmt.Errorf("%s", reason)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 80 {
			snippet = snippet[:80]
		}
		reason := fmt.Sprintf("辅助模型返回 %d：%s", resp.StatusCode, snippet)
		s.noteFailure(healthKey, reason)
		return "", fmt.Errorf("%s", reason)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		reason := "辅助模型响应不是合法 JSON"
		s.noteFailure(healthKey, reason)
		return "", fmt.Errorf("%s", reason)
	}
	text, kinds, stop := pickDescription(protocol, parsed)
	if text == "" {
		reason := fmt.Sprintf("辅助模型只返回 %s、无描述正文（stop_reason=%s）", kinds, stop)
		s.noteFailure(healthKey, reason)
		return "", fmt.Errorf("%s", reason)
	}
	s.noteSuccess(healthKey)
	return text, nil
}

func helperEndpoint(p *config.Profile, protocol string) (endpoint, host string, err error) {
	base := strings.TrimSpace(p.Upstream)
	if base == "" {
		return "", "", fmt.Errorf("方案 %q 未配置上游地址", p.Name)
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("方案 %q 上游地址无效", p.Name)
	}
	path := "/v1/messages"
	if protocol == "responses" {
		path = strings.TrimSpace(p.ResponsesPath)
		if path == "" {
			path = "/v1/responses"
		}
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String(), u.Host, nil
}

func buildHelperBody(protocol, model, b64, mediaType string) []byte {
	if mediaType == "" {
		mediaType = "image/png"
	}
	var v any
	if protocol == "responses" {
		v = map[string]any{
			"model":        model,
			"instructions": helperInstruction,
			"input": []any{map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{map[string]any{
					"type":      "input_image",
					"image_url": "data:" + mediaType + ";base64," + b64,
				}},
			}},
			"store":  false,
			"stream": false,
		}
	} else {
		v = map[string]any{
			"model":      model,
			"max_tokens": 4096,
			"stream":     false,
			"messages": []any{map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{
						"type": "base64", "media_type": mediaType, "data": b64,
					}},
					map[string]any{"type": "text", "text": helperInstruction},
				},
			}},
		}
	}
	raw, _ := json.Marshal(v)
	return raw
}

// pickDescription extracts prose from a helper reply, falling back to a
// thinking/reasoning block (reasoning models often exhaust tokens in thinking).
func pickDescription(protocol string, parsed map[string]any) (text, kinds, stop string) {
	if protocol == "responses" {
		out, _ := parsed["output"].([]any)
		kindSet := map[string]bool{}
		for _, ov := range out {
			o, _ := ov.(map[string]any)
			if o == nil {
				continue
			}
			if typ, _ := o["type"].(string); typ != "" {
				kindSet[typ] = true
			}
		}
		kinds = joinKinds(kindSet)
		if st, _ := parsed["status"].(string); st != "" {
			stop = st
		}
		for _, ov := range out {
			o, _ := ov.(map[string]any)
			if o == nil || o["type"] != "message" {
				continue
			}
			content, _ := o["content"].([]any)
			for _, cv := range content {
				c, _ := cv.(map[string]any)
				if c == nil || c["type"] != "output_text" {
					continue
				}
				if t, _ := c["text"].(string); t != "" {
					text += t + "\n"
				}
			}
		}
		text = strings.TrimSpace(text)
		if text == "" {
			if ot, ok := parsed["output_text"]; ok {
				switch t := ot.(type) {
				case []any:
					parts := make([]string, 0, len(t))
					for _, x := range t {
						if s, ok := x.(string); ok {
							parts = append(parts, s)
						}
					}
					text = strings.TrimSpace(strings.Join(parts, "\n"))
				case string:
					text = strings.TrimSpace(t)
				}
			}
		}
		if text == "" {
			for _, ov := range out {
				o, _ := ov.(map[string]any)
				if o == nil || o["type"] == "reasoning" {
					continue
				}
				content, _ := o["content"].([]any)
				for _, cv := range content {
					c, _ := cv.(map[string]any)
					if c != nil {
						if t, _ := c["text"].(string); t != "" {
							text += t + "\n"
						}
					}
				}
			}
			text = strings.TrimSpace(text)
		}
		if text == "" {
			for _, ov := range out {
				o, _ := ov.(map[string]any)
				if o == nil || o["type"] != "reasoning" {
					continue
				}
				text = strings.TrimSpace(text + reasoningText(o))
			}
		}
		return clampDescription(text), kinds, stop
	}

	content, _ := parsed["content"].([]any)
	kindSet := map[string]bool{}
	for _, cv := range content {
		b, _ := cv.(map[string]any)
		if b == nil {
			continue
		}
		if typ, _ := b["type"].(string); typ != "" {
			kindSet[typ] = true
		}
	}
	kinds = joinKinds(kindSet)
	if st, _ := parsed["stop_reason"].(string); st != "" {
		stop = st
	}
	for _, cv := range content {
		b, _ := cv.(map[string]any)
		if b == nil || b["type"] != "text" {
			continue
		}
		if t, _ := b["text"].(string); t != "" {
			text += t + "\n"
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		for _, cv := range content {
			b, _ := cv.(map[string]any)
			if b == nil || b["type"] != "thinking" {
				continue
			}
			if t, _ := b["thinking"].(string); t != "" {
				text += t + "\n"
			}
		}
		text = strings.TrimSpace(text)
	}
	return clampDescription(text), kinds, stop
}

func reasoningText(o map[string]any) string {
	var parts []string
	if arr, ok := o["summary"].([]any); ok {
		for _, x := range arr {
			switch v := x.(type) {
			case string:
				parts = append(parts, v)
			case map[string]any:
				if t, _ := v["text"].(string); t != "" {
					parts = append(parts, t)
				}
			}
		}
	}
	if arr, ok := o["content"].([]any); ok {
		for _, x := range arr {
			if v, ok := x.(map[string]any); ok {
				if t, _ := v["text"].(string); t != "" {
					parts = append(parts, t)
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}

func joinKinds(set map[string]bool) string {
	if len(set) == 0 {
		return "无内容"
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	return strings.Join(keys, "+")
}

func (s *Service) cooldown(key string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.health[key]
	if h == nil || h.until.IsZero() || time.Now().After(h.until) {
		return time.Time{}, false
	}
	return h.until, true
}

func (s *Service) noteFailure(key, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.health[key]
	if h == nil {
		h = &helperHealth{}
		s.health[key] = h
	}
	h.fails++
	if h.fails >= helperFailLimit {
		h.until = time.Now().Add(helperCooldown)
		h.fails = 0
		s.log.Warn("图片桥接：辅助模型连续失败，进入冷却", "helper", key, "reason", reason)
	}
}

func (s *Service) noteSuccess(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.health[key]; h != nil {
		h.fails = 0
		h.until = time.Time{}
	}
}
