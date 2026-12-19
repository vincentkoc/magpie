package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

// openAIStreamUsage is the usage chunk OpenAI's Chat API ends a stream
// with when asked for it (stream_options.include_usage): prompt_tokens
// takes in the 1920 read from the cache.
const openAIStreamUsage = `{"prompt_tokens":2006,"completion_tokens":300,"total_tokens":2306,"prompt_tokens_details":{"cached_tokens":1920,"audio_tokens":0},"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"accepted_prediction_tokens":0,"rejected_prediction_tokens":0}}`

// Each stream counts the same 2006-token prompt. Some report its cache
// only after giving the full count, leaving no ordinary input at all.
var promptStreams = []struct {
	name               string
	input, read, write int
	chunks             []string
}{
	{"openai", 86, 1920, 0, []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":null}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[],"usage":` + openAIStreamUsage + `}`,
	}},
	{"cache on the first count only", 86, 1920, 0, []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":2006,"completion_tokens":0,"total_tokens":2006,"prompt_tokens_details":{"cached_tokens":1920}}}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":2006,"completion_tokens":300,"total_tokens":2306}}`,
	}},
	{"prompt first, cache last", 86, 1920, 0, []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":2006,"completion_tokens":0,"total_tokens":2006}}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":300,"total_tokens":300,"prompt_tokens_details":{"cached_tokens":1920}}}`,
	}},
	{"all read on the last count", 0, 2006, 0, []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":2006}}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":2006,"completion_tokens":300,"prompt_tokens_details":{"cached_tokens":2006}}}`,
	}},
	{"cache alone on the last count", 0, 2006, 0, []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":2006}}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":300}}`,
		`{"id":"c1","choices":[],"usage":{"prompt_tokens_details":{"cached_tokens":2006}}}`,
	}},
	{"the last count writes the rest", 0, 1920, 86, []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":2006,"prompt_tokens_details":{"cached_tokens":1920}}}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":300,"prompt_tokens_details":{"cache_write_tokens":86}}}`,
	}},
}

// chatStreamer answers every request with chunks, as a stream.
func chatStreamer(t *testing.T, chunks []string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			io.WriteString(w, "data: "+c+"\n\n")
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A Responses client asking a Chat provider is told input_tokens as the
// whole prompt, the cache among it, never the prompt and the cache again
// (cyberestro on X: Codex's input_tokens was the prompt and its cache
// together, its cache hit rate under half, and it compacted early). The
// ledger records the same prompt split into input, reads and writes.
func TestResponsesInputTokensCountTheCacheOnce(t *testing.T) {
	for _, s := range promptStreams {
		for _, stream := range []string{"true", "false"} {
			t.Run(s.name+" stream="+stream, func(t *testing.T) {
				fresh(t)
				up := chatStreamer(t, s.chunks)
				if err := provider.Save(provider.Provider{ID: "fake", Name: "Fake", Key: "k", Models: []string{"m1"}, Chat: up.URL + "/v1"}); err != nil {
					t.Fatal(err)
				}
				code, reply := post(t, "/v1/responses", `{"model":"fake/m1","input":"hi","stream":`+stream+`}`)
				if code != 200 {
					t.Fatalf("%d %s", code, reply)
				}
				var u struct {
					Input   int `json:"input_tokens"`
					Total   int `json:"total_tokens"`
					Details struct {
						Cached  int `json:"cached_tokens"`
						Written int `json:"cache_write_tokens"`
					} `json:"input_tokens_details"`
				}
				found := false
				if stream == "true" {
					for _, ev := range events(reply) {
						if ev["type"] == "response.completed" {
							b, _ := json.Marshal(ev["response"].(map[string]any)["usage"])
							found = json.Unmarshal(b, &u) == nil
						}
					}
				} else {
					var whole struct {
						Usage json.RawMessage `json:"usage"`
					}
					found = json.Unmarshal([]byte(reply), &whole) == nil && json.Unmarshal(whole.Usage, &u) == nil
				}
				if !found {
					t.Fatalf("no usage in %s", reply)
				}
				if u.Input != 2006 || u.Details.Cached != s.read || u.Details.Written != s.write || u.Total != 2306 {
					t.Errorf("usage %+v; want 2006 input, %d read, %d written, 2306 total", u, s.read, s.write)
				}
				if r := lastUsage(t); r.Input != s.input || r.CacheRead != s.read || r.CacheWrite != s.write || r.Output != 300 {
					t.Errorf("recorded in %d, read %d, written %d, out %d; want %d, %d, %d, 300", r.Input, r.CacheRead, r.CacheWrite, r.Output, s.input, s.read, s.write)
				}
			})
		}
	}
}

// A Messages client and the record of a Chat passthrough agree on the split.
func TestChatStreamPromptCountedOnceEverywhere(t *testing.T) {
	for _, s := range promptStreams {
		t.Run(s.name, func(t *testing.T) {
			fresh(t)
			up := chatStreamer(t, s.chunks)
			if err := provider.Save(provider.Provider{ID: "fake", Name: "Fake", Key: "k", Models: []string{"m1"}, Chat: up.URL + "/v1"}); err != nil {
				t.Fatal(err)
			}
			code, reply := post(t, "/v1/messages", `{"model":"fake/m1","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if code != 200 {
				t.Fatalf("%d %s", code, reply)
			}
			if u := messagesUsage(t, reply); u["input_tokens"] != s.input || u["cache_read_input_tokens"] != s.read || u["cache_creation_input_tokens"] != s.write {
				t.Errorf("messages usage %v; want %d input, %d read, %d written", u, s.input, s.read, s.write)
			}
			code, reply = post(t, "/v1/chat/completions", `{"model":"fake/m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if code != 200 {
				t.Fatalf("%d %s", code, reply)
			}
			if r := lastUsage(t); r.Input != s.input || r.CacheRead != s.read || r.CacheWrite != s.write {
				t.Errorf("chat passthrough recorded in %d, read %d, written %d; want %d, %d, %d", r.Input, r.CacheRead, r.CacheWrite, s.input, s.read, s.write)
			}
		})
	}
}

// A Gemini stream can name the cache on an early or a late chunk.
func TestGeminiStreamPromptCountedOnce(t *testing.T) {
	for _, c := range []struct {
		name, first, last string
		input, read       int
	}{
		{"cache first", `,"cachedContentTokenCount":40`, "", 60, 40},
		{"all cached last", "", `,"cachedContentTokenCount":100`, 0, 100},
	} {
		t.Run(c.name, func(t *testing.T) {
			chunks := []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"Read"}]}}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":1` + c.first + `}}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"ing."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10` + c.last + `}}`,
			}
			out := toAnthropic(t, (&codeAssistDecoder{}).decode, chunks...)
			if u := usageOfType(t, out, "message_delta"); u["input_tokens"] != float64(c.input) || u["cache_read_input_tokens"] != float64(c.read) {
				t.Errorf("message_delta usage %v; want %d input, %d read", u, c.input, c.read)
			}
			s := newSniffer(provider.Gemini, "text/event-stream")
			for _, chunk := range chunks {
				s.write([]byte("data: " + chunk + "\n\n"))
			}
			if u := s.usage(); u.Input != c.input || u.CacheRead != c.read || u.Output != 10 {
				t.Errorf("sniffed in %d, read %d, out %d; want %d, %d, 10", u.Input, u.CacheRead, u.Output, c.input, c.read)
			}
		})
	}
}
