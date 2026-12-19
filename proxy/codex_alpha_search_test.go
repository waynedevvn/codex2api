package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// standalone 搜索透传：请求体、上游状态码与响应体原样带回，OAuth 凭据注入。
func TestCodexAlphaSearchHandler_PassesThroughRequestAndResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const searchBody = `{"id":"srch_1","model":"gpt-5.6-sol","commands":{"search_query":[{"q":"golang generics"}]}}`
	const upstreamResult = `{"output":[{"type":"message","content":[{"type":"output_text","text":"results"}]}],"encrypted_output":"gAAAA"}`

	var seenBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenBody = readUpstreamRequestBody(r)
		if got := r.Header.Get("Authorization"); got != "Bearer at-search" {
			t.Errorf("Authorization = %q, want Bearer at-search", got)
		}
		if got := r.Header.Get("chatgpt-account-id"); got != "acc-s" {
			t.Errorf("chatgpt-account-id = %q, want acc-s", got)
		}
		if got := r.Header.Get("Originator"); got != Originator {
			t.Errorf("Originator = %q, want %q", got, Originator)
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "codex-") {
			t.Errorf("User-Agent = %q, want codex client UA", r.Header.Get("User-Agent"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstreamResult))
	}))
	defer upstream.Close()

	codexAlphaSearchURLForTest = upstream.URL
	defer func() { codexAlphaSearchURLForTest = "" }()

	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 2})
	store.AddAccount(&auth.Account{DBID: 2, UpstreamType: auth.UpstreamOpenAIResponses, BaseURL: upstream.URL, APIKey: "sk-relay", Models: []string{"gpt-5.6-sol"}})
	store.AddAccount(&auth.Account{DBID: 1, AccessToken: "at-search", AccountID: "acc-s", PlanType: "plus"})
	handler := NewHandler(store, nil, nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader([]byte(searchBody)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = req

	handler.CodexAlphaSearchHandler(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if string(seenBody) != searchBody {
		t.Errorf("upstream body = %s, want verbatim passthrough", seenBody)
	}
	if rec.Body.String() != upstreamResult {
		t.Errorf("response body = %s, want verbatim upstream result", rec.Body.String())
	}
}

// 客户端塞进来的 prompt_cache_key 在转发前被剥离，避免上游 400（issue #433）；其余字段保持原样。
func TestCodexAlphaSearchHandler_StripsPromptCacheKey(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const searchBody = `{"id":"srch_9","model":"gpt-5.6-sol","prompt_cache_key":"abc-123","commands":{"search_query":[{"q":"golang generics"}]}}`

	var seenBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenBody = readUpstreamRequestBody(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":[]}`))
	}))
	defer upstream.Close()

	codexAlphaSearchURLForTest = upstream.URL
	defer func() { codexAlphaSearchURLForTest = "" }()

	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 2})
	store.AddAccount(&auth.Account{DBID: 1, AccessToken: "at-search", AccountID: "acc-s", PlanType: "plus"})
	handler := NewHandler(store, nil, nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(searchBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = req

	handler.CodexAlphaSearchHandler(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(string(seenBody), "prompt_cache_key") {
		t.Errorf("upstream body = %s, want prompt_cache_key stripped", seenBody)
	}
	if !strings.Contains(string(seenBody), `"model":"gpt-5.6-sol"`) ||
		!strings.Contains(string(seenBody), `"search_query"`) {
		t.Errorf("upstream body = %s, want other fields preserved", seenBody)
	}
}

// 上游 4xx 原样透传（保留 CLI 能理解的真实错误语义），不包装成 502。
func TestCodexAlphaSearchHandler_PassesThroughUpstreamError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_exceeded"}}`))
	}))
	defer upstream.Close()

	codexAlphaSearchURLForTest = upstream.URL
	defer func() { codexAlphaSearchURLForTest = "" }()

	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 2})
	store.AddAccount(&auth.Account{DBID: 1, AccessToken: "at-search", PlanType: "plus"})
	handler := NewHandler(store, nil, nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"id":"srch_2","model":"gpt-5.6-sol"}`))
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = req

	handler.CodexAlphaSearchHandler(ctx)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 passthrough; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "rate_limit_exceeded") {
		t.Errorf("body = %s, want upstream error payload", rec.Body.String())
	}
}

func TestCodexAlphaSearchHandler_GrokOnlyKeyReturns503(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 2})
	store.AddAccount(&auth.Account{
		DBID:         1,
		UpstreamType: auth.UpstreamGrok,
		BaseURL:      "http://example.invalid",
		APIKey:       "sk-relay",
		Models:       []string{"gpt-5.5"},
		PlanType:     "api",
	})
	handler := NewHandler(store, nil, nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"id":"srch_3","model":"gpt-5.5"}`))
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = req
	ctx.Set(contextAPIKeyID, int64(3))
	store.SetAPIKeyUpstreamChannel(3, database.UpstreamChannelGrok)

	handler.CodexAlphaSearchHandler(ctx)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
}

func TestCodexAlphaSearchHandler_MixedPoolExcludesGrok(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var relayCalls, grokCalls atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayCalls.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(relay.Close)
	grok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grokCalls.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(grok.Close)

	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 1})
	t.Cleanup(store.Stop)
	store.AddAccount(&auth.Account{DBID: 1, UpstreamType: auth.UpstreamOpenAIResponses, BaseURL: relay.URL, APIKey: "sk-relay", Models: []string{"gpt-4.1"}})
	store.AddAccount(&auth.Account{DBID: 2, UpstreamType: auth.UpstreamGrok, BaseURL: grok.URL, APIKey: "sk-grok", Models: []string{"grok-4.6"}})

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"grok-4.6","commands":{"search_query":[{"q":"go"}]}}`))
	NewHandler(store, nil, nil, nil).CodexAlphaSearchHandler(ctx)
	if rec.Code != http.StatusServiceUnavailable || relayCalls.Load() != 0 || grokCalls.Load() != 0 {
		t.Fatalf("status = %d, relay calls = %d, Grok calls = %d; body=%s", rec.Code, relayCalls.Load(), grokCalls.Load(), rec.Body.String())
	}
}

func TestCodexAlphaSearchHandler_RelayDropsPriorTurnState(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer sk-relay" {
			t.Errorf("upstream credentials = %q, want only relay authorization", got)
		}
		if got := r.Header.Get("Cookie"); got != "" {
			t.Errorf("upstream received caller cookies")
		}
		if got := r.Header.Values(codexTurnStateHeader); len(got) != 0 {
			t.Errorf("upstream received %d prior turn-state values", len(got))
		}
		_, _ = io.WriteString(w, `{"status":"completed","output":[]}`)
	}))
	t.Cleanup(upstream.Close)

	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 1})
	t.Cleanup(store.Stop)
	native := &auth.Account{DBID: 1, AccessToken: "at-search", PlanType: "plus"}
	store.AddAccount(native)
	store.MarkCooldown(native, time.Minute, "server")
	store.AddAccount(&auth.Account{
		DBID: 2, UpstreamType: auth.UpstreamOpenAIResponses, BaseURL: upstream.URL, APIKey: "sk-relay",
		Models: []string{"gpt-4.1"}, ResponsesIdentityMode: auth.ResponsesIdentityModeAPI,
	})

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"gpt-4.1","commands":{"search_query":[{"q":"go"}]}}`))
	ctx.Request.Header.Set("Authorization", "Bearer sk-client")
	ctx.Request.Header.Set("Cookie", "session=caller")
	ctx.Request.Header.Set(codexTurnStateHeader, "prior-oauth-turn")
	ctx.Request.Header[strings.ToLower(codexTurnStateHeader)] = []string{"prior-oauth-turn"}
	NewHandler(store, nil, nil, nil).CodexAlphaSearchHandler(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

func TestCodexAlphaSearchHandler_RelayRejectsOversizedInput(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("oversized request reached relay")
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(upstream.Close)
	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 1})
	t.Cleanup(store.Stop)
	store.AddAccount(&auth.Account{DBID: 1, UpstreamType: auth.UpstreamOpenAIResponses, BaseURL: upstream.URL, APIKey: "sk-relay", Models: []string{"gpt-4.1"}})
	handler := NewHandler(store, nil, nil, nil)

	for _, tc := range []struct {
		name, commands, history, wantError string
	}{
		{"oversized query", `{"search_query":[{"q":"` + strings.Repeat("x", 64<<10) + `"}]}`, "", "search input exceeds"},
		{"too many commands across arrays", `{"search_query":[{}` + strings.Repeat(",{}", 79) + `],"open":[{}` + strings.Repeat(",{}", 79) + `]}`, "", "search commands exceed"},
		{"combined commands and history", `{"search_query":[{"q":"` + strings.Repeat("x", 14000) + `"},{"q":"` + strings.Repeat("x", 14000) + `"}]}`, strings.Repeat("h", 7000), "search input exceeds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			body := `{"model":"gpt-4.1","input":"` + tc.history + `","commands":` + tc.commands + `}`
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(body))
			handler.CodexAlphaSearchHandler(ctx)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.wantError) {
				t.Fatalf("status = %d, want 400 with %q; body=%.200s", rec.Code, tc.wantError, rec.Body.String())
			}
		})
	}
}

func TestCodexAlphaSearchHandler_RelayOnlyKeyTranslatesSearch(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const answer = "Go supports generics [1]. [1] https://go.dev/blog/intro-generics"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer sk-relay" {
			t.Errorf("upstream request = %s, auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		body := gjson.ParseBytes(readUpstreamRequestBody(r))
		for field, want := range map[string]string{
			"model": "gpt-6.2-sol", "tools": `[{"type":"web_search"}]`, "stream": "false",
			"max_output_tokens": "512", "reasoning.effort": "low",
		} {
			if got := body.Get(field).String(); got != want {
				t.Errorf("%s = %q, want %q", field, got, want)
			}
		}
		input := body.Get("input").String()
		for _, want := range []string{"golang generics", "recency", "go.dev", "turn0search0", "earlier results", "type parameters", "weather", "recent assistant reply", "recent user request"} {
			if !strings.Contains(input, want) {
				t.Errorf("input missing %q: %s", want, input)
			}
		}
		if strings.Contains(input, "unrelated system message") {
			t.Errorf("input includes system history: %s", input)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_search","status":"completed","output":[
			{"type":"web_search_call","action":{"type":"search","query":"golang generics"}},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"`+answer+`","annotations":[
				{"type":"url_citation","url":"https://go.dev/blog/intro-generics","title":"An Introduction to Generics"},
				{"type":"url_citation","url":"https://go.dev/blog/intro-generics","title":"Duplicate"},
				{"type":"file_citation","url":"https://example.com/ignore"}
			]}]}],"usage":{"input_tokens":20,"output_tokens":12,"total_tokens":32}}`)
	}))
	t.Cleanup(upstream.Close)
	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 1})
	t.Cleanup(store.Stop)
	store.AddAccount(&auth.Account{DBID: 1, AccessToken: "at-search", PlanType: "plus"})
	relay := &auth.Account{DBID: 2, UpstreamType: auth.UpstreamOpenAIResponses, BaseURL: upstream.URL + "/v1", APIKey: "sk-relay", Models: []string{"gpt-6.2-sol"}}
	store.AddAccount(relay)
	store.ApplyAccountGroups(relay.ID(), []int64{10})
	store.SetAPIKeyAllowedGroups(3, []int64{10})
	store.ApplyAccountAllowedAPIKeys(relay.ID(), []int64{3})

	handler := NewHandler(store, nil, nil, nil)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Set(contextAPIKeyID, int64(3))
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{
		"id":"srch_4","model":"gpt-6.2-sol","max_output_tokens":512,
		"commands":{"search_query":[{"q":"golang generics","recency":30,"domains":["go.dev"]}],
			"open":[{"ref_id":"turn0search0","lineno":10}],"find":[{"ref_id":"turn0search0","pattern":"type parameters"}],
			"click":[{"ref_id":"turn0search0","id":1}],"weather":[{"location":"Hanoi"}]},
		"input":[{"role":"system","content":"unrelated system message"},
			{"role":"assistant","content":[{"type":"output_text","text":"recent assistant reply"}]},
			{"role":"user","content":[{"type":"input_text","text":"recent user request"}]}]}`))
	handler.CodexAlphaSearchHandler(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	result := gjson.Parse(rec.Body.String())
	if got := result.Get("output").String(); got != answer {
		t.Errorf("output = %q, want %q", got, answer)
	}
	if got := result.Get("results").Raw; got != `[{"type":"web","url":"https://go.dev/blog/intro-generics","title":"An Introduction to Generics"}]` {
		t.Errorf("unexpected results: %s", got)
	}
	if result.Get("encrypted_output").Exists() || relay.GetActiveRequests() != 0 {
		t.Errorf("encrypted_output present or relay slot still held: body=%s active=%d", rec.Body.String(), relay.GetActiveRequests())
	}
}

func TestCodexAlphaSearchRelaySelectsFinalAnswer(t *testing.T) {
	const preliminary = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Preliminary","annotations":[{"type":"url_citation","url":"https://example.com/preliminary"}]}]}`
	const answer = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Final answer","annotations":[{"type":"url_citation","url":"https://example.com/final"}]}]}`
	const commentary = `{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Commentary"}]}`
	for _, tc := range []struct {
		name, messages string
	}{
		{"last unphased answer", answer + "," + commentary},
		{"explicit final answer takes precedence", strings.Replace(answer, `"role":"assistant"`, `"role":"assistant","phase":"final_answer"`, 1) + "," + preliminary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"status":"completed","output":[` + preliminary + `,{"type":"web_search_call"},` + tc.messages + `]}`
			result, valid := translateAlphaSearchRelayResponse([]byte(body))
			if !valid || result.Output != "Final answer" {
				t.Errorf("valid = %v, output = %q, want final answer only", valid, result.Output)
			}
			if len(result.Results) != 1 || result.Results[0].URL != "https://example.com/final" {
				t.Errorf("citations = %v, want final citation only", result.Results)
			}
		})
	}
}

func TestCodexAlphaSearchHandler_RelayMalformedResponseRecordsFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const model = "gpt-4.1"
	relay := &auth.Account{DBID: 1, UpstreamType: auth.UpstreamOpenAIResponses, APIKey: "sk-relay", Models: []string{model}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A cooldown can arrive from another request after this attempt starts.
		relay.SetModelCooldownUntil(model, "rate_limit", time.Now().Add(time.Minute))
		_, _ = io.WriteString(w, `{"status":"completed","output":null,"usage":{"input_tokens":20,"output_tokens":12,"total_tokens":32}}`)
	}))
	t.Cleanup(upstream.Close)
	relay.BaseURL = upstream.URL

	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 1})
	t.Cleanup(store.Stop)
	store.AddAccount(relay)
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"gpt-4.1","commands":{"search_query":[{"q":"go"}]}}`))
	NewHandler(store, db, nil, nil).CodexAlphaSearchHandler(ctx)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
	}
	if relay.FailureStreak != 1 || relay.SuccessStreak != 0 || relay.GetActiveRequests() != 0 || relay.ModelCooldownRemaining(model) <= 0 {
		t.Errorf("failures = %d, successes = %d, active = %d, cooldown = %v", relay.FailureStreak, relay.SuccessStreak, relay.GetActiveRequests(), relay.ModelCooldownRemaining(model))
	}
	db.FlushUsageLogs()
	now := time.Now()
	logs, err := db.ListUsageLogsByTimeRange(context.Background(), now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("got %d usage logs, want one", len(logs))
	}
	log := logs[0]
	if log.AccountID != relay.ID() || log.StatusCode != http.StatusBadGateway || log.UpstreamErrorKind != "server" || log.InputTokens != 20 || log.OutputTokens != 12 || log.TotalTokens != 32 {
		t.Errorf("usage account=%d status=%d kind=%q input=%d output=%d total=%d", log.AccountID, log.StatusCode, log.UpstreamErrorKind, log.InputTokens, log.OutputTokens, log.TotalTokens)
	}
}

func TestCodexAlphaSearchHandler_RelayPreservesUpstreamError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const upstreamError = `{"error":{"message":"Invalid relay credential","type":"authentication_error"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := gjson.ParseBytes(readUpstreamRequestBody(r))
		if model := body.Get("model").String(); model != "gpt-4.1-direct" {
			t.Errorf("model = %q, want mapped relay model", model)
		}
		if effort := body.Get("reasoning.effort").String(); effort != "medium" {
			t.Errorf("reasoning effort = %q, want medium", effort)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, upstreamError)
	}))
	t.Cleanup(upstream.Close)
	store := newOpenAIResponsesRelayStoreWithModelMapping(upstream.URL)
	t.Cleanup(store.Stop)

	handler := NewHandler(store, nil, nil, nil)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{
		"model":"client-alias","reasoning":{"effort":"medium"},"commands":{"search_query":[{"q":"go"}]}}`))
	handler.CodexAlphaSearchHandler(ctx)
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != upstreamError {
		t.Fatalf("status = %d, body = %s, want 401 and original error JSON", rec.Code, rec.Body.String())
	}
}

// TestCodexAlphaSearchHandler_KeepsJSONResponseAliveWhileReadingBody 验证读取静默的
// 非流式 JSON 响应体时会发送 HTTP 102，同时保留最终 JSON 响应。
func TestCodexAlphaSearchHandler_KeepsJSONResponseAliveWhileReadingBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousInterval := continuousRetryKeepaliveInterval
	continuousRetryKeepaliveInterval = 5 * time.Millisecond
	t.Cleanup(func() { continuousRetryKeepaliveInterval = previousInterval })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write([]byte(`{"output":[]}`))
	}))
	defer upstream.Close()
	codexAlphaSearchURLForTest = upstream.URL
	defer func() { codexAlphaSearchURLForTest = "" }()

	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 2})
	store.AddAccount(&auth.Account{DBID: 1, AccessToken: "at-search", PlanType: "plus"})
	handler := NewHandler(store, nil, nil, nil)
	engine := gin.New()
	engine.POST("/v1/alpha/search", handler.CodexAlphaSearchHandler)
	server := httptest.NewServer(engine)
	defer server.Close()

	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/alpha/search", strings.NewReader(`{"model":"gpt-5.6-sol"}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	informational := make(chan int, 1)
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		select {
		case informational <- code:
		default:
		}
		return nil
	}}
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer response.Body.Close()
	select {
	case code := <-informational:
		if code != http.StatusProcessing {
			t.Fatalf("informational status = %d, want %d", code, http.StatusProcessing)
		}
	case <-time.After(time.Second):
		t.Fatal("alpha search did not emit HTTP 102 while reading response body")
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if response.StatusCode != http.StatusOK || string(body) != `{"output":[]}` {
		t.Fatalf("response = %d %q, want 200 JSON", response.StatusCode, body)
	}
}
