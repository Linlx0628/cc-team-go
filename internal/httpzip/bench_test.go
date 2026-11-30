package httpzip

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"strings"
	"testing"
)

// sseEvent returns a representative Claude-style SSE delta frame. Real
// streams flush once per frame, so per-frame CPU at level 6 is not free.
func sseEvent(i int) []byte {
	return []byte(fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"%s\"}}\n\n",
		strings.Repeat("payload segment ", 20)))
}

func benchStreaming(b *testing.B, level int) {
	const frames = 60
	frame := sseEvent(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var sink bytes.Buffer
		zw, err := gzip.NewWriterLevel(&sink, level)
		if err != nil {
			b.Fatal(err)
		}
		for f := 0; f < frames; f++ {
			zw.Write(frame)
			zw.Flush()
		}
		zw.Close()
		if sink.Len() == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkSSEStreamLevel6(b *testing.B) { benchStreaming(b, gzip.DefaultCompression) }
func BenchmarkSSEStreamLevel1(b *testing.B) { benchStreaming(b, gzip.BestSpeed) }

func TestSSEStreamingRatio(t *testing.T) {
	const frames = 60
	frame := sseEvent(0)
	for _, level := range []int{gzip.DefaultCompression, gzip.BestSpeed} {
		var sink bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&sink, level)
		for f := 0; f < frames; f++ {
			zw.Write(frame)
			zw.Flush()
		}
		zw.Close()
		raw := len(frame) * frames
		t.Logf("level=%d raw=%d gz=%d ratio=%.2fx", level, raw, sink.Len(), float64(raw)/float64(sink.Len()))
	}
}
