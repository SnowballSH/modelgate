package models

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const openRouterPrices = `"input_usd_per_mtok":1,"output_usd_per_mtok":1,"cache_read_usd_per_mtok":1,"cache_write_usd_per_mtok":1`

func TestLoadTableOpenRouterRow(t *testing.T) {
	table, err := LoadTable(writeTable(t, `{"models":{"m":{"provider":"openrouter","provider_model":"a/m","openrouter":{"only":["h/fp8","i"]},`+openRouterPrices+`}}}`))
	if err != nil {
		t.Fatal(err)
	}
	m, _ := table.Resolve("m")
	if m.UpstreamAPI != UpstreamChatCompletions || !slices.Equal(m.OpenRouterHosts, []string{"h/fp8", "i"}) {
		t.Errorf("model = %+v", m)
	}
}

func TestLoadTableRejectsUnusableOpenRouterRows(t *testing.T) {
	for _, tc := range []struct{ name, fields, want string }{
		{"no hosts block", `"provider":"openrouter"`, "at least one host"},
		{"no hosts", `"provider":"openrouter","openrouter":{"only":[]}`, "at least one host"},
		{"empty host", `"provider":"openrouter","openrouter":{"only":[""]}`, "empty host"},
		{"responses", `"provider":"openrouter","upstream_api":"responses","openrouter":{"only":["h"]}`, "upstream_api"},
		{"another provider", `"provider":"openai","openrouter":{"only":["h"]}`, "only valid for openrouter"},
		{"web search", `"provider":"openrouter","openrouter":{"only":["h"]},"web_search":{"tool":"web_search","usd_per_search":1,"max_uses":1,"input_tokens_per_search":1}`, "web_search is only valid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadTable(writeTable(t, fmt.Sprintf(`{"models":{"m":{"provider_model":"a/m",%s,%s}}}`, tc.fields, openRouterPrices)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
