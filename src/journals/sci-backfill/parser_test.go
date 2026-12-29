package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

type captureS3Put struct {
	called bool
	input  *s3.PutObjectInput
	body   []byte
}

func (c *captureS3Put) PutObject(_ context.Context, params *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.called = true
	c.input = params
	b, err := io.ReadAll(params.Body)
	if err != nil {
		return nil, err
	}
	c.body = b
	return &s3.PutObjectOutput{}, nil
}

func TestDirectS3RawUploadPathAndIntegrity(t *testing.T) {
	const uuid = "4c6c9bcd-5590-4c64-b814-743a706ea181"
	payload := []byte("zstd-artifact-bytes")
	backfill := settings{Mode: "backfill", RunID: "sci-historical-full-v1"}

	// 1. Valid backfill upload checks exact bucket, owner, key, content-type, MD5 and body.
	cap := &captureS3Put{}
	if err := uploadRawArtifact(context.Background(), cap, backfill, uuid, payload); err != nil {
		t.Fatalf("unexpected upload error: %v", err)
	}
	if !cap.called {
		t.Fatal("PutObject was not called")
	}
	wantKey := "processed_docs/journal_pickle_v1/" + uuid + ".json.zst"
	if got := aws.ToString(cap.input.Bucket); got != "tiangong" {
		t.Fatalf("bucket=%q want tiangong", got)
	}
	if got := aws.ToString(cap.input.ExpectedBucketOwner); got != "339712838008" {
		t.Fatalf("owner=%q want 339712838008", got)
	}
	if got := aws.ToString(cap.input.Key); got != wantKey {
		t.Fatalf("key=%q want %q", got, wantKey)
	}
	if got := aws.ToString(cap.input.ContentType); got != "application/octet-stream" {
		t.Fatalf("content-type=%q want application/octet-stream", got)
	}
	sum := md5.Sum(payload)
	wantMD5 := base64.StdEncoding.EncodeToString(sum[:])
	if got := aws.ToString(cap.input.ContentMD5); got != wantMD5 {
		t.Fatalf("content-md5=%q want %q", got, wantMD5)
	}
	if !bytes.Equal(cap.body, payload) {
		t.Fatal("uploaded body bytes mismatch")
	}

	// 2. Smoke mode must NEVER upload to S3.
	smoke := settings{Mode: "smoke", RunID: "smoke-test"}
	capSmoke := &captureS3Put{}
	if err := uploadRawArtifact(context.Background(), capSmoke, smoke, uuid, payload); err == nil || capSmoke.called {
		t.Fatalf("smoke mode must reject upload: err=%v called=%v", err, capSmoke.called)
	}

	// 3. Invalid UUID / path traversal / empty payload must be rejected before calling S3.
	for _, bad := range []string{"", "../" + uuid, "sub/" + uuid, uuid + ".json.zst", "NOT-A-UUID"} {
		capBad := &captureS3Put{}
		if err := uploadRawArtifact(context.Background(), capBad, backfill, bad, payload); err == nil || capBad.called {
			t.Fatalf("bad id %q must be rejected: err=%v called=%v", bad, err, capBad.called)
		}
	}
	capEmpty := &captureS3Put{}
	if err := uploadRawArtifact(context.Background(), capEmpty, backfill, uuid, nil); err == nil || capEmpty.called {
		t.Fatalf("empty payload must be rejected: err=%v called=%v", err, capEmpty.called)
	}
}
