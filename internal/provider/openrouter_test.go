package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SnowballSH/modelgate/internal/oai"
)

var testRouting = OpenRouterRouting{
	Only: []string{"host/fp8"}, ZDR: true, DataCollection: "deny",
	MaxPrice: OpenRouterMaxPrice{Prompt: 1.4, Completion: 4.4},
}

const openRouterAnswer = `{"id":"gen-1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"cost":0.5}}`

func openRouterServer(t *testing.T, handler http.HandlerFunc) RoutedOpenRouter {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client := NewOpenRouterClient(srv.URL, "test-key", srv.Client())
	client.http.sleep = func(time.Duration) {}
	return client.Route(testRouting)
}

func TestOpenRouterSendsRoutingAndReadsCost(t *testing.T) {
	var sent map[string]json.RawMessage
	routed := openRouterServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != chatCompletionsPath {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&sent)
		fmt.Fprint(w, openRouterAnswer)
	})
	resp, err := routed.Chat(t.Context(), chatRequest())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"only":["host/fp8"],"zdr":true,"data_collection":"deny","max_price":{"prompt":1.4,"completion":4.4}}`
	if string(sent["provider"]) != want {
		t.Errorf("provider = %s, want %s", sent["provider"], want)
	}
	if string(sent["model"]) != `"gpt-test"` {
		t.Errorf("model = %s", sent["model"])
	}
	if resp.Usage.CostUSD != 0.5 {
		t.Errorf("cost = %v, want 0.5", resp.Usage.CostUSD)
	}
	if public, _ := json.Marshal(resp); strings.Contains(string(public), "cost") {
		t.Errorf("the cost reaches the public wire: %s", public)
	}
}

func TestOpenRouterErrorClasses(t *testing.T) {
	cases := []struct {
		status    int
		errorType string
		want      error
	}{
		{402, `","limit_source":"openrouter_in_flight_budget`, ErrRateLimited},
		{402, `payment_required","limit_source":"openrouter_in_flight_budget`, ErrRateLimited},
		{402, `","limit_source":"openrouter_credits`, ErrAuth},
		{403, `","limit_source":"openrouter_key_limit`, ErrAuth},
		{403, `","flagged_input":"x`, ErrInvalidRequest},
		{402, "payment_required", ErrAuth},
		{402, "", ErrAuth},
		{403, "permission_denied", ErrAuth},
		{403, "content_policy_violation", ErrInvalidRequest},
		{403, "refusal", ErrInvalidRequest},
		{400, "context_length_exceeded", ErrContextLengthExceeded},
		{429, "rate_limit_exceeded", ErrRateLimited},
		{503, "provider_overloaded", ErrUnavailable},
		{400, "invalid_request", ErrInvalidRequest},
	}
	for _, tc := range cases {
		body := fmt.Sprintf(`{"error":{"code":%d,"message":"nope","metadata":{"error_type":"%s"}}}`, tc.status, tc.errorType)
		for place, httpStatus := range map[string]int{"status": tc.status, "inside a 200": 200} {
			t.Run(fmt.Sprintf("%d %s %s", tc.status, tc.errorType, place), func(t *testing.T) {
				routed := openRouterServer(t, func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(httpStatus)
					fmt.Fprint(w, body)
				})
				if _, err := routed.Chat(t.Context(), chatRequest()); !errors.Is(err, tc.want) {
					t.Errorf("err = %v, want %v", err, tc.want)
				}
			})
		}
	}
}

func TestOpenRouterRetriesAnInBodyFailureOnlyWhenNothingWasCharged(t *testing.T) {
	const failure = `"error":{"code":502,"message":"down","metadata":{"error_type":"provider_unavailable"}}`
	for _, tc := range []struct {
		name, first string
		wantCalls   int32
		wantCost    float64
		wantErr     bool
	}{
		{"free", `{` + failure + `}`, 2, 0.5, false},
		{"charged", `{` + failure + `,"usage":{"prompt_tokens":10,"cost":0.25}}`, 1, 0.25, true},
		{"partial answer", `{"choices":[{"message":{"content":"par"},"finish_reason":"error",` + failure + `}],"usage":{"cost":0.25}}`, 1, 0.25, true},
		{"partial answer without usage", `{"choices":[{"message":{"content":"par"},"finish_reason":"error"}]}`, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			routed := openRouterServer(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					fmt.Fprint(w, tc.first)
					return
				}
				fmt.Fprint(w, openRouterAnswer)
			})
			resp, err := routed.Chat(t.Context(), chatRequest())
			if (err != nil) != tc.wantErr || calls.Load() != tc.wantCalls || resp.Usage.CostUSD != tc.wantCost {
				t.Errorf("err = %v, calls = %d, cost = %v", err, calls.Load(), resp.Usage.CostUSD)
			}
		})
	}
}

func TestOpenRouterStreamFailureIsAnErrorAndKeepsItsUsage(t *testing.T) {
	routed := openRouterServer(t, func(w http.ResponseWriter, r *http.Request) {
		for _, line := range []string{
			": OPENROUTER PROCESSING",
			`data: {"id":"g","choices":[{"index":0,"delta":{"content":"par"},"finish_reason":null}]}`,
			`data: {"id":"g","error":{"code":502,"message":"gone"},"choices":[{"index":0,"delta":{"content":""},"finish_reason":"error"}],"usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11,"cost":0.125}}`,
			"data: [DONE]",
		} {
			fmt.Fprint(w, line+"\n\n")
		}
	})
	var chunks []oai.ChatChunk
	err := routed.ChatStream(t.Context(), chatRequest(), func(c oai.ChatChunk) error {
		chunks = append(chunks, c)
		return nil
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if len(chunks) != 2 || len(chunks[1].Choices) != 0 || chunks[1].Usage == nil || chunks[1].Usage.CostUSD != 0.125 {
		t.Fatalf("chunks = %+v", chunks)
	}
}

func TestOpenRouterUsageChunkCarriesNoRepeatedChoice(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11,"cost":0.125}`
	for name, lines := range map[string][]string{
		"repeated finish": {
			`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`,
			`{"choices":[{"index":0,"delta":{"content":""},"finish_reason":"stop"}],` + usage + `}`,
		},
		"only finish": {`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}],` + usage + `}`},
	} {
		t.Run(name, func(t *testing.T) {
			routed := openRouterServer(t, func(w http.ResponseWriter, r *http.Request) {
				for _, line := range lines {
					fmt.Fprintf(w, "data: %s\n\n", line)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			})
			finishes, usages := 0, 0
			if err := routed.ChatStream(t.Context(), chatRequest(), func(c oai.ChatChunk) error {
				finishes += len(c.Choices)
				if c.Usage != nil {
					usages++
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if finishes != 1 || usages != 1 {
				t.Errorf("finishes = %d, usage chunks = %d, want one of each", finishes, usages)
			}
		})
	}
}

func TestOpenRouterLogsA403TypeWithoutItsMessage(t *testing.T) {
	logs := captureLogs(t)
	routed := openRouterServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"code":403,"message":"private words","metadata":{"error_type":"permission_denied"}}}`)
	})
	_, _ = routed.Chat(t.Context(), chatRequest())
	if got := logs.String(); !strings.Contains(got, "permission_denied") || strings.Contains(got, "private words") {
		t.Errorf("logs = %s", got)
	}
}
