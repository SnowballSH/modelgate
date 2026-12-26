package server

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SnowballSH/modelgate/internal/accounting"
	"github.com/SnowballSH/modelgate/internal/models"
	"github.com/SnowballSH/modelgate/internal/provider"
)

const openRouterTable = `{"models":{
	"glm-5.4":{"provider":"openrouter","provider_model":"z-ai/glm-5.4","openrouter":{"only":["host/fp8"]},
		"input_usd_per_mtok":1.4,"output_usd_per_mtok":4.4,"cache_read_usd_per_mtok":0.26,"cache_write_usd_per_mtok":1.4,"default_max_tokens":1000},
	"gpt-5":{"provider":"openai","provider_model":"gpt-5","input_usd_per_mtok":1,"output_usd_per_mtok":1,"cache_read_usd_per_mtok":1,"cache_write_usd_per_mtok":1}}}`

type openRouterEnv struct {
	*dualEnv
	sent []map[string]json.RawMessage
}

func newOpenRouterEnv(t *testing.T, breakerThreshold int, handler http.HandlerFunc) (*openRouterEnv, string) {
	t.Helper()
	env := &openRouterEnv{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer or-upstream-key" {
			t.Errorf("Authorization is not the openrouter key")
		}
		var body map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		env.sent = append(env.sent, body)
		handler(w, r)
	}))
	t.Cleanup(upstream.Close)
	openaiUpstream := httptest.NewServer(openaiChatResponse())
	t.Cleanup(openaiUpstream.Close)

	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, []byte(openRouterTable), 0o600); err != nil {
		t.Fatal(err)
	}
	table, err := models.LoadTable(path)
	if err != nil {
		t.Fatal(err)
	}
	s := testStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	acct := accounting.New(s, 100, nil)
	up := Upstreams{
		OpenAI:            provider.NewOpenAIClient(openaiUpstream.URL, "k", openaiUpstream.Client()),
		OpenAIBreaker:     provider.NewBreaker(breakerThreshold, time.Minute, nowFn),
		OpenRouter:        provider.NewOpenRouterClient(upstream.URL, "or-upstream-key", upstream.Client()),
		OpenRouterBreaker: provider.NewBreaker(breakerThreshold, time.Minute, nowFn),
	}
	m := NewMetrics(100)
	handlerUnderTest := NewPublicHandler(NewGuards(s, acct, table, 1000, 8, nowFn), table, acct, s, up, m,
		PublicConfig{DefaultMaxTokens: 4096, MaxOutputTokens: 128_000, MaxBodyBytes: 1 << 20, RequestDeadline: 5 * time.Second}, nowFn)
	env.dualEnv = &dualEnv{handler: handlerUnderTest, store: s, acct: acct, metrics: m, now: now}
	auth, _ := insertTestKey(t, s, nil)
	return env, auth
}

func (e *openRouterEnv) spend(t *testing.T) float64 {
	t.Helper()
	spend, err := e.store.MonthSpendByProvider(t.Context(), accounting.Month(e.now), models.ProviderOpenRouter)
	if err != nil {
		t.Fatal(err)
	}
	return spend
}

func glmBody(extra string) string {
	return `{"model":"glm-5.4","messages":[{"role":"user","content":"hi"}]` + extra + `}`
}

func answering(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

const glmAnswer = `{"id":"g","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100,"cost":%v}}`

func TestOpenRouterRequestCarriesTheRowsRoutingAndOneCap(t *testing.T) {
	for _, tc := range []struct{ extra, wantCap string }{
		{``, "1000"},
		{`,"max_tokens":50`, "50"},
		{`,"max_completion_tokens":60`, "60"},
		{`,"max_tokens":50,"max_completion_tokens":60`, "60"},
	} {
		env, auth := newOpenRouterEnv(t, 5, answering(fmt.Sprintf(glmAnswer, 0)))
		rec := doDual(env.dualEnv, auth, glmBody(tc.extra+`,"provider":{"only":["elsewhere"]}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		sent := env.sent[0]
		if string(sent["max_tokens"]) != tc.wantCap || sent["max_completion_tokens"] != nil {
			t.Errorf("%q: max_tokens = %s, max_completion_tokens = %s", tc.extra, sent["max_tokens"], sent["max_completion_tokens"])
		}
		want := `{"only":["host/fp8"],"zdr":true,"data_collection":"deny","max_price":{"prompt":1.4,"completion":4.4}}`
		if string(sent["provider"]) != want {
			t.Errorf("provider = %s, want %s", sent["provider"], want)
		}
	}
}

func TestOpenRouterRefusesServerTools(t *testing.T) {
	env, auth := newOpenRouterEnv(t, 5, answering(fmt.Sprintf(glmAnswer, 0)))
	if rec := doDual(env.dualEnv, auth, glmBody(`,"tools":[{"type":"openrouter:web_search"}]`)); rec.Code != http.StatusBadRequest || len(env.sent) != 0 {
		t.Errorf("status = %d after %d upstream calls, want 400 and none", rec.Code, len(env.sent))
	}
	if rec := doDual(env.dualEnv, auth, glmBody(`,"tools":[{"type":"function","function":{"name":"f"}}]`)); rec.Code != http.StatusOK {
		t.Errorf("a function tool answered %d", rec.Code)
	}
}

func TestOpenRouterBooksTheLargerOfTableAndReportedCost(t *testing.T) {
	const tableCost = (1000*1.4 + 100*4.4) / 1e6
	for reported, want := range map[float64]float64{0: tableCost, 0.0001: tableCost, 0.75: 0.75} {
		env, auth := newOpenRouterEnv(t, 5, answering(fmt.Sprintf(glmAnswer, reported)))
		doDual(env.dualEnv, auth, glmBody(""))
		if got := env.spend(t); math.Abs(got-want) > 1e-12 {
			t.Errorf("reported %v: booked %v, want %v", reported, got, want)
		}
	}
}

func TestOpenRouterFailureInsideA200IsAnErrorAndBooksItsUsage(t *testing.T) {
	env, auth := newOpenRouterEnv(t, 5, answering(`{"error":{"code":502,"message":"x"},"usage":{"prompt_tokens":10,"cost":0.25}}`))
	rec := doDual(env.dualEnv, auth, glmBody(""))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
	if got := env.spend(t); got != 0.25 {
		t.Errorf("booked %v, want 0.25", got)
	}
}

func TestOpenRouterCutStreamBooksTheOutputBoundWithoutAnEffort(t *testing.T) {
	env, auth := newOpenRouterEnv(t, 5, answering("data: {\"id\":\"g\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n"))
	body := glmBody(`,"stream":true`)
	doDual(env.dualEnv, auth, body)
	want := (float64((len(body)+3)/4)*1.4 + 1000*4.4) / 1e6
	if got := env.spend(t); math.Abs(got-want) > 1e-12 {
		t.Errorf("booked %v, want %v", got, want)
	}
}

func TestOpenRouterRefusalsSpareTheBreakerAndCreditFailuresOpenOnlyItsOwn(t *testing.T) {
	errorType := "refusal"
	env, auth := newOpenRouterEnv(t, 1, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"error":{"code":403,"message":"x","metadata":{"error_type":%q}}}`, errorType)
	})
	for range 2 {
		if rec := doDual(env.dualEnv, auth, glmBody("")); rec.Code != http.StatusBadRequest {
			t.Fatalf("refusal status = %d, want 400", rec.Code)
		}
	}
	errorType = "permission_denied"
	doDual(env.dualEnv, auth, glmBody(""))
	calls := len(env.sent)
	doDual(env.dualEnv, auth, glmBody(""))
	if len(env.sent) != calls {
		t.Error("the openrouter circuit stayed closed after a credential failure")
	}
	if rec := doDual(env.dualEnv, auth, `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusOK {
		t.Errorf("openai answered %d behind the openrouter circuit", rec.Code)
	}
}

func TestNewRefusesOpenRouterModelWithoutKey(t *testing.T) {
	cfg := assemblyConfig(t)
	if err := os.WriteFile(cfg.ModelsConfigFile, []byte(openRouterTable), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.OpenAIAPIKeyFile = cfg.AnthropicAPIKeyFile
	if _, err := New(cfg, http.NotFoundHandler()); err == nil || !strings.Contains(err.Error(), "OPENROUTER_API_KEY_FILE") {
		t.Fatalf("err = %v, want OPENROUTER_API_KEY_FILE named", err)
	}
}
