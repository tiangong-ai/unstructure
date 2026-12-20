package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"local/sci-ingest-pilot/internal/artifact"
)

func TestStructuredReceipt(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	const ok = `{"task_id":"` + id + `","state":"SUCCESS"}`
	const body = `{"sci_profile":"mineru-4.4.6/sci-v2","result":[{"page_number":1,"type":"list","text":"first","items":["first"]}]}`
	for _, tc := range []struct {
		name, status, payload, state string
		uncertain                    bool
	}{
		{"success", ok, body, "SUCCESS", false},
		{"pending", `{"task_id":"` + id + `","state":"PENDING"}`, "", "PENDING", false},
		{"wrong id", `{"task_id":"other","state":"SUCCESS"}`, "", "", true},
		{"missing profile", ok, `{"result":[{"type":"title","text":"x","page_number":1}]}`, "", false},
		{"invalid block", ok, `{"sci_profile":"mineru-4.4.6/sci-v2","result":[{"text":"x","page_number":1}]}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test" || r.Method != "GET" {
					t.Error("invalid request")
				}
				switch r.URL.Path {
				case "/tasks/" + id + "/status":
					w.Write([]byte(tc.status))
				case "/tasks/" + id + "/result":
					if tc.payload == "" {
						t.Error("premature download")
					}
					w.Write([]byte(tc.payload))
				default:
					t.Error("unexpected endpoint")
				}
			}))
			defer s.Close()
			raw, state, err := structuredResult(context.Background(), s.Client(), s.URL, "test", id)
			if state != tc.state || (err != nil) != (tc.state == "") || errors.Is(err, errUncertain) != tc.uncertain {
				t.Fatalf("state %q, err %v", state, err)
			}
			if state == "SUCCESS" {
				doc, e := artifact.Parse(raw, id)
				if e != nil || doc.Result.Profile != artifact.Structured || string(doc.Result.Chunks[0]) != `{"page_number":1,"type":"list","text":"first","items":["first"]}` {
					t.Fatal("lost evidence")
				}
			}
		})
	}
}
