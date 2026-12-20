package artifact

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const Structured = "mineru-4.4.6/sci-v2"

type Response struct {
	TaskID string `json:"task_id"`
	State  string `json:"state"`
	Result struct {
		Profile string            `json:"sci_profile,omitempty"`
		Chunks  []json.RawMessage `json:"result"`
	} `json:"result"`
}

func Parse(raw []byte, expectedTaskID string) (Response, error) {
	var response Response
	if err := json.Unmarshal(raw, &response); err != nil {
		return response, fmt.Errorf("decode MinerU response: %w", err)
	}
	if response.State != "SUCCESS" || response.TaskID == "" || len(response.Result.Chunks) == 0 ||
		(expectedTaskID != "" && response.TaskID != expectedTaskID) {
		return response, errors.New("MinerU response does not match the successful task")
	}
	if response.Result.Profile != "" && response.Result.Profile != Structured {
		return response, errors.New("unknown SCI profile")
	}
	// Ordinary prose may have no type even with chunk_type=true. Preserve
	// the raw response and require usable text and page provenance in that case.
	typed, pagedText := false, true
	lastPage := 0
	for _, chunk := range response.Result.Chunks {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(chunk, &fields); err != nil {
			return response, errors.New("invalid MinerU chunk")
		}
		var text string
		if len(fields["text"]) == 0 || bytes.Equal(fields["text"], []byte("null")) || json.Unmarshal(fields["text"], &text) != nil {
			return response, errors.New("MinerU chunk is missing text")
		}
		if response.Result.Profile == Structured {
			var page int
			if strings.TrimSpace(text) == "" || json.Unmarshal(fields["page_number"], &page) != nil || page < 1 || page < lastPage || len(fields["type"]) == 0 || bytes.Equal(fields["type"], []byte("null")) {
				return response, errors.New("invalid structured block")
			}
			lastPage = page
		}
		if value := fields["type"]; len(value) != 0 && !bytes.Equal(value, []byte("null")) {
			var kind string
			if json.Unmarshal(value, &kind) != nil || strings.TrimSpace(kind) == "" {
				return response, errors.New("invalid MinerU block type")
			}
			typed = true
		} else if !typed && pagedText {
			var page int
			pagedText = strings.TrimSpace(text) != "" && json.Unmarshal(fields["page_number"], &page) == nil &&
				page > 0 && page >= lastPage
			lastPage = page
		}
	}
	if !typed && !pagedText {
		return response, errors.New("untyped MinerU blocks require nonblank text and ordered positive pages")
	}
	return response, nil
}

func Compress(raw []byte) ([]byte, error) {
	writer, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(9)))
	if err != nil {
		return nil, err
	}
	defer writer.Close()
	return writer.EncodeAll(raw, nil), nil
}

func Decompress(compressed []byte) ([]byte, error) {
	reader, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(128<<20))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return reader.DecodeAll(compressed, nil)
}
