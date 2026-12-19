package main

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/tiktoken-go/tokenizer"
)

func TestEmbeddingBatchLimits(t *testing.T) {
	docs := make([]metadata, 1001)
	for i := range docs {
		docs[i].Text = "first\n\nsecond\nthird"
	}
	for _, tc := range []struct{ tokens, want int }{{1, 1000}, {8000, 37}} {
		got, err := embeddingBatch(docs, func(s string) (int, error) {
			if s != "first second third" {
				t.Fatalf("embedding text changed: %q", s)
			}
			return tc.tokens, nil
		})
		if err != nil || len(got) != tc.want {
			t.Fatalf("%d tokens per input: got %d inputs, want %d: %v", tc.tokens, len(got), tc.want, err)
		}
	}
}

func TestEmbeddingNewlineFallback(t *testing.T) {
	raw := "a\nb"
	input, err := embeddingBatch([]metadata{{Text: raw}, {Text: "normal\ntext"}}, func(s string) (int, error) {
		if s == "a b" {
			return maxInputTokens + 1, nil
		}
		return len(s), nil
	})
	if err != nil || !reflect.DeepEqual(input, []string{raw, "normal text"}) {
		t.Fatalf("fallback: %v %v", input, err)
	}
	if _, err = embeddingBatch([]metadata{{Text: raw}}, func(string) (int, error) { return maxInputTokens + 1, nil }); err == nil {
		t.Fatal("both inputs too large")
	}
}

func TestWideRowAndOversizeCell(t *testing.T) {
	count := func(s string) (int, error) { return len(s), nil }
	left, right := strings.Repeat("海", 4000), strings.Repeat("x", 5000)
	block := "<table><thead><tr><th>Left</th><th>Right</th></tr></thead><tbody><tr><td>" + left + "</td><td>" + right + "</td></tr><tr><td>after</td><td>end</td></tr></tbody></table>"
	got, err := splitLongTables(block, count, 8100)
	if err != nil || len(got) != 4 {
		t.Fatalf("parts %d, err %v", len(got), err)
	}
	for i, part := range got {
		if len(part) > maxInputTokens || !strings.HasPrefix(part, "<table") || !strings.HasSuffix(part, "</table>") {
			t.Fatalf("invalid part %d", i)
		}
	}
	for _, s := range got[:2] {
		if !strings.Contains(s, "<th>Left</th>") || strings.Contains(s, "Right") {
			t.Fatal("incorrect first header")
		}
	}
	if strings.Count(got[0]+got[1], "海") != 4000 || !strings.Contains(got[2], right) || !strings.Contains(got[2], "<th>Right</th>") || !strings.Contains(got[3], "<td>after</td>") {
		t.Fatal("lost data or column identity")
	}
}

func TestLongMergedText(t *testing.T) {
	raw := strings.Repeat("论文 αβ ", 2500) + strings.Repeat("长", 5000)
	var parts []string
	if err := appendBounded(raw, func(s string) (int, error) { return len(s), nil }, &parts); err != nil {
		t.Fatal(err)
	}
	if strings.Join(parts, "") != raw {
		t.Fatal("content changed")
	}
	for _, part := range parts {
		if len(part) > maxInputTokens || strings.TrimSpace(part) == "" {
			t.Fatal("invalid fragment")
		}
	}
}

func TestDecodedLease(t *testing.T) {
	var p parserResponse
	p.Result.Chunks = []json.RawMessage{make([]byte, (1<<20)-1)}
	if paperLease(p) != 180 {
		t.Fatal("normal lease changed")
	}
	p.Result.Chunks = append(p.Result.Chunks, json.RawMessage("0"))
	if paperLease(p) != 600 {
		t.Fatal("large document lease")
	}
}

func TestPythonLongTables(t *testing.T) {
	data, err := os.ReadFile("testdata/python-long-tables.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Input    string
		Expected []string
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	codec, err := tokenizer.Get(tokenizer.Cl100kBase)
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range fixtures {
		got, err := splitLongTables(f.Input, codec.Count, 8100)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, f.Expected) {
			lengths := func(parts []string) []int {
				var out []int
				for _, p := range parts {
					out = append(out, strings.Count(p, "<tr>"))
				}
				return out
			}
			t.Errorf("fixture %d: rows per part Go=%v Python=%v", i, lengths(got), lengths(f.Expected))
			if len(got) > 0 && len(f.Expected) > 0 {
				t.Logf("first part Go %.240q, Python %.240q", got[0], f.Expected[0])
			}
		}
	}
}
