package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/yetone/magpie/internal/provider"
)

// #1784: the served tier is read only where a reply says it, in the shapes
// OpenAI's, Anthropic's and Gemini's APIs document, never from the ask.
func TestUpstreamTierShapes(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{`{"id":"c1","object":"chat.completion.chunk","service_tier":"default","choices":[]}`, "default"},
		{`{"type":"response.completed","response":{"id":"r1","service_tier":"priority","usage":{}}}`, "priority"},
		{`{"id":"r1","object":"response","service_tier":"flex"}`, "flex"},
		{`{"type":"message_start","message":{"id":"m1","usage":{"input_tokens":3,"service_tier":"priority"}}}`, "priority"},
		{`{"type":"message_delta","usage":{"output_tokens":3,"service_tier":"standard"}}`, "standard"},
		{`{"usageMetadata":{"serviceTier":"standard"}}`, "standard"},
		{`{"usageMetadata":{"serviceTier":1}}`, ""},
		{`{"serviceTier":"priority","usageMetadata":{}}`, ""},
		{`{"type":"response.completed","response":{"id":"r1","usage":{}}}`, ""},
		{`{"service_tier":null}`, ""},
		{`{"service_tier":"` + strings.Repeat("x", 40) + `"}`, ""},
		{`not json "service_tier"`, ""},
	} {
		if got := upstreamTier([]byte(c.body)); got != c.want {
			t.Errorf("%s: %q, want %q", c.body, got, c.want)
		}
	}

	s := &usageSniffer{}
	s.parse([]byte(`{"type":"message_start","message":{"usage":{"input_tokens":3,"service_tier":"priority"}}}`))
	if s.u.Tier != "priority" {
		t.Errorf("sniffer: %+v", s.u)
	}

	for _, c := range []struct {
		proto      provider.Protocol
		body, want string
	}{
		{provider.Anthropic, `{"speed":"fast"}`, "fast"},
		{provider.Anthropic, `{"service_tier":"standard_only"}`, "standard_only"},
		{provider.Responses, `{"service_tier":"ultrafast"}`, "ultrafast"},
		{provider.Chat, `{"service_tier":1}`, ""},
		{provider.Gemini, `{"serviceTier":"flex"}`, "flex"},
		{provider.Gemini, `{"serviceTier":1}`, ""},
		{provider.Gemini, `{"service_tier":"priority"}`, ""},
		// a long body, asked through its split (topValue): the tier after the
		// conversation, one inside it that isn't the request's, none at all
		{provider.Responses, `{"input":[{"role":"user","content":"` + strings.Repeat("words ", 8000) + `"}],"service_tier":"priority"}`, "priority"},
		{provider.Responses, `{"input":[{"role":"user","content":"x","service_tier":"flex","pad":"` + strings.Repeat("words ", 8000) + `"}]}`, ""},
		{provider.Anthropic, `{"messages":[{"role":"user","content":"` + strings.Repeat("words ", 8000) + `"}],"speed":"fast"}`, "fast"},
		{provider.Chat, `{"messages":[{"role":"user","content":"` + strings.Repeat("words ", 8000) + `"}],"service_tier":1}`, ""},
	} {
		if got := bodyTier(c.proto, []byte(c.body)); got != c.want {
			t.Errorf("%s %s: %q", c.proto, c.body, got)
		}
	}
}

// Gemini may serve a priority request at standard. A reply that says
// nothing about the tier leaves that part of the record empty.
func TestGeminiTierRecorded(t *testing.T) {
	for _, c := range []struct {
		method, key, tier, served string
	}{
		{"generateContent", "serviceTier", `,"serviceTier":"standard"`, "standard"},
		{"streamGenerateContent", "service_tier", `,"serviceTier":"standard"`, "standard"},
		{"streamGenerateContent", "serviceTier", "", ""},
	} {
		t.Run(c.method+"/"+c.served, func(t *testing.T) {
			fresh(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if got := gjson.GetBytes(body, "serviceTier").String(); got != "priority" {
					t.Errorf("sent %q, want priority", got)
				}
				reply := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":1` + c.tier + `}}`
				if strings.Contains(r.URL.Path, ":streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					reply = sse("data: " + reply)
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				io.WriteString(w, reply)
			}))
			t.Cleanup(up.Close)
			if err := provider.Save(provider.Provider{ID: "gm", Name: "Gemini", Key: "k", Gemini: up.URL + "/v1beta", Models: []string{"gemini-4-neon"}}); err != nil {
				t.Fatal(err)
			}
			body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"` + c.key + `":"priority"}`
			code, reply := post(t, "/v1beta/models/gm/gemini-4-neon:"+c.method, body)
			if code != 200 || !strings.Contains(reply, "hello") {
				t.Fatalf("%d %s", code, reply)
			}
			if r := lastUsage(t); r.TierAsked != "priority" || r.TierSent != "priority" || r.TierServed != c.served {
				t.Errorf("asked %q, sent %q, served %q, want priority, priority, %q", r.TierAsked, r.TierSent, r.TierServed, c.served)
			}
		})
	}
}

// Priority can cost more. Rebuilding a request for a different API
// must not turn its vendor's tier on.
func TestGeminiTierStaysOnItsAPI(t *testing.T) {
	const model = "gemini-4-neon"
	req, err := parseGemini([]byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"serviceTier":"priority"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.OwnTier = true
	vertex, err := buildVertex(req, model)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"chat":        buildChat(req, model, "", false),
		"responses":   buildResponses(req, model, "", false),
		"vertex":      vertex,
		"code assist": buildCodeAssistSent(req, model, "gemini"),
	} {
		if strings.Contains(string(body), "priority") {
			t.Errorf("%s inherited Gemini's tier: %s", name, body)
		}
	}
}
