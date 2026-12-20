package artifact

import (
	"bytes"
	"strings"
	"testing"
)

func TestOptionalProseType(t *testing.T) {
	const body = `{"page_number":1,"text":"first"}`
	const next = `{"page_number":2,"text":"second","type":null}`
	const title = `{"type":"title","text":"heading"}`
	for _, tc := range []struct {
		name, blocks string
		ok           bool
	}{
		{"omitted", body, true},
		{"explicit null", next, true},
		{"same and later page", body + "," + body + "," + next, true},
		{"mixed", title + "," + body, true},
		{"historical typed", title, true},
		{"empty", "", false},
		{"no page", `{"text":"x"}`, false},
		{"no text", `{"page_number":1}`, false},
		{"bad text", `{"text":123,"page_number":1}`, false},
		{"null text", title + `,{"text":null}`, false},
		{"blank", body + `,{"text":"  ","page_number":1}`, false},
		{"zero page", `{"text":"x","page_number":0}`, false},
		{"negative page", `{"text":"x","page_number":-1}`, false},
		{"fractional page", `{"text":"x","page_number":1.1}`, false},
		{"string page", `{"text":"x","page_number":"1"}`, false},
		{"backwards", next + "," + body, false},
		{"blank label", `{"text":"x","type":" "}`, false},
		{"bad label", `{"text":"x","type":false}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"task_id":"a","state":"SUCCESS","result":{"result":[` + tc.blocks + `]}}`)
			got, err := Parse(raw, "a")
			if (err == nil) != tc.ok {
				t.Fatalf("valid=%t, err=%v", tc.ok, err)
			}
			if !tc.ok {
				return
			}
			var chunks []string
			for _, b := range got.Result.Chunks {
				chunks = append(chunks, string(b))
			}
			if strings.Join(chunks, ",") != tc.blocks {
				t.Fatal("changed original blocks")
			}
			if _, err := Parse(raw, "b"); err == nil {
				t.Fatal("wrong task")
			}
			if _, err := Parse(bytes.Replace(raw, []byte("SUCCESS"), []byte("FAILURE"), 1), "a"); err == nil {
				t.Fatal("wrong state")
			}
		})
	}
}
