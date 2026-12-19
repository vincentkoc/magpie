package gateway

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

// A subscription remembers the text of the answer to recognize the
// next turn. Its reasoning and stop reason are not part of that text.
func relayText(t testing.TB, stream bool, n int) {
	const part = "the quick brown fox jumps over 狐 "
	events := make(chan Event, n+4)
	events <- Event{Kind: KStart, Model: "claude-sonnet-5-5"}
	events <- Event{Kind: KThink, Text: "thinking"}
	for range n {
		events <- Event{Kind: KText, Text: part}
	}
	events <- Event{Kind: KText, Text: "done"}
	events <- Event{Kind: KStop, Stop: "stop"}
	close(events)

	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req := &Request{Model: "claude-sonnet-5-5", Stream: stream}
	ends := 0
	code, msg := relay(&sinkRW{}, r, provider.Chat, "Claude Code", req, events, &Usage{},
		func() { t.Fatal("aborted") }, nil, func(said, stop string, ok bool) {
			ends++
			if !ok || stop != "stop" || said != strings.Repeat(part, n)+"done" {
				t.Fatalf("ended with %d bytes, stop %q, ok %v", len(said), stop, ok)
			}
		})
	if ends != 1 || code != 200 || msg != "" {
		t.Fatalf("ended %d times, reply %d %s", ends, code, msg)
	}
}

func TestRelayTextGrowsLinearly(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			relayText(t, stream, 0) // only the final "done" block
			relayText(t, stream, 1) // the second block starts the rope
			// Copying the answer so far on each delta takes sixteen
			// times the space for four times the text.
			small := allocBytes(func() { relayText(t, stream, 256) })
			large := allocBytes(func() { relayText(t, stream, 1024) })
			if !raceOn && large > 8*small {
				t.Fatalf("256 deltas allocated %d bytes, 1024 allocated %d", small, large)
			}
		})
	}
}

func BenchmarkRelayText(b *testing.B) {
	for _, stream := range []bool{false, true} {
		for _, n := range []int{64, 1024} {
			b.Run(fmt.Sprintf("stream=%v/%d", stream, n), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					relayText(b, stream, n)
				}
			})
		}
	}
}
