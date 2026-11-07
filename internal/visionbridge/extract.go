package visionbridge

import "strings"

// imageRef is an in-place replaceable image block.
type imageRef struct {
	b64       string
	mediaType string
	fresh     bool
	tooLarge  bool
	hash      string
	replace   func(text string)
}

// extractImages inspects a parsed request body and returns image references.
func extractImages(protocol string, parsed map[string]any) []imageRef {
	if protocol == "responses" {
		return extractResponses(parsed)
	}
	return extractAnthropic(parsed)
}

func extractAnthropic(parsed map[string]any) []imageRef {
	msgs, _ := parsed["messages"].([]any)
	if len(msgs) == 0 {
		return nil
	}
	freshStart := anthropicFreshStart(msgs)
	out := make([]imageRef, 0, 2)
	for mi, mv := range msgs {
		msg, _ := mv.(map[string]any)
		if msg == nil {
			continue
		}
		content, _ := msg["content"].([]any)
		if len(content) == 0 {
			continue
		}
		fresh := mi >= freshStart
		for idx, cv := range content {
			block, _ := cv.(map[string]any)
			if block == nil {
				continue
			}
			switch block["type"] {
			case "image":
				if ref := imageBlockRef(content, idx, block, fresh); ref != nil {
					out = append(out, *ref)
				}
			case "tool_result":
				inner, _ := block["content"].([]any)
				for t, iv := range inner {
					tb, _ := iv.(map[string]any)
					if tb == nil || tb["type"] != "image" {
						continue
					}
					if ref := imageBlockRef(inner, t, tb, fresh); ref != nil {
						out = append(out, *ref)
					}
				}
			}
		}
	}
	return out
}

func imageBlockRef(arr []any, idx int, block map[string]any, fresh bool) *imageRef {
	src, _ := block["source"].(map[string]any)
	if src == nil || src["type"] != "base64" {
		return nil
	}
	data, _ := src["data"].(string)
	if data == "" {
		return nil
	}
	mt, _ := src["media_type"].(string)
	if mt == "" {
		mt = "image/png"
	}
	b64 := strings.ReplaceAll(data, "\n", "")
	ref := &imageRef{b64: b64, mediaType: mt, fresh: fresh, tooLarge: len(b64) > maxImageB64, hash: imageHash(b64)}
	ref.replace = func(text string) {
		arr[idx] = map[string]any{"type": "text", "text": text}
	}
	return ref
}

func extractResponses(parsed map[string]any) []imageRef {
	items, _ := parsed["input"].([]any)
	if len(items) == 0 {
		return nil
	}
	freshStart := responsesFreshStart(items)
	out := make([]imageRef, 0, 2)
	for i, iv := range items {
		item, _ := iv.(map[string]any)
		if item == nil {
			continue
		}
		fresh := i >= freshStart
		typ, _ := item["type"].(string)
		switch {
		case typ == "message" || typ == "":
			content, _ := item["content"].([]any)
			out = append(out, scanResponsesPart(content, "content", fresh)...)
		case strings.HasSuffix(typ, "_call_output"):
			content, _ := item["output"].([]any)
			out = append(out, scanResponsesPart(content, "output", fresh)...)
		}
	}
	return out
}

func scanResponsesPart(arr []any, field string, fresh bool) []imageRef {
	out := make([]imageRef, 0, 1)
	if len(arr) == 0 {
		return out
	}
	textType := responsesTextType(arr, field)
	for j, cv := range arr {
		block, _ := cv.(map[string]any)
		if block == nil || block["type"] != "input_image" {
			continue
		}
		raw, _ := block["image_url"].(string)
		b64, mt, ok := parseDataURL(raw)
		if !ok {
			continue
		}
		ref := imageRef{b64: b64, mediaType: mt, fresh: fresh, tooLarge: len(b64) > maxImageB64, hash: imageHash(b64)}
		idx := j
		ref.replace = func(text string) {
			arr[idx] = map[string]any{"type": textType, "text": text}
		}
		out = append(out, ref)
	}
	return out
}

func parseDataURL(raw string) (b64, mediaType string, ok bool) {
	const prefix = "data:image/"
	if !strings.HasPrefix(raw, prefix) {
		return "", "", false
	}
	rest := raw[len(prefix):]
	semi := strings.Index(rest, ";base64,")
	if semi <= 0 {
		return "", "", false
	}
	mediaType = "image/" + rest[:semi]
	data := rest[semi+len(";base64,"):]
	data = strings.Join(strings.Fields(data), "")
	if data == "" {
		return "", "", false
	}
	return data, mediaType, true
}

func responsesTextType(arr []any, field string) string {
	if field == "content" {
		return "input_text"
	}
	for _, v := range arr {
		b, _ := v.(map[string]any)
		if b == nil {
			continue
		}
		if typ, _ := b["type"].(string); strings.HasSuffix(typ, "_text") {
			return typ
		}
	}
	return "input_text"
}

// freshStart rules: replay protocols resend history; the trailing run of
// client-authored items is this turn.
func responsesFreshStart(items []any) int {
	i := len(items) - 1
	for i >= 0 {
		item, _ := items[i].(map[string]any)
		if item == nil {
			break
		}
		typ, _ := item["type"].(string)
		isUser := typ == "message" && item["role"] == "user"
		isToolOut := strings.HasSuffix(typ, "_call_output")
		if !isUser && !isToolOut {
			break
		}
		i--
	}
	return i + 1
}

func anthropicFreshStart(msgs []any) int {
	i := len(msgs) - 1
	for i >= 0 {
		msg, _ := msgs[i].(map[string]any)
		if msg == nil || msg["role"] != "user" {
			break
		}
		i--
	}
	return i + 1
}
