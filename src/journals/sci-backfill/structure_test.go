package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tiktoken-go/tokenizer"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"local/sci-ingest-pilot/internal/r9"
)

// Offline candidate only. Snippet expands the display after retrieval.
// Keep neighboring labels out of embedding and keyword inputs.
type piece struct {
	Snippet          string
	Text, Body, Kind string
	Page, Source     int
	Context          []int
}
type sample struct {
	I       int
	A, B, S []json.RawMessage
}
type comparison struct {
	I    int
	Old  []string
	New  []piece
	Kept []r9.Block
}

func groupUnits(rows []string, header string, budget int, count func(string) (int, error)) ([]string, error) {
	var parts []string
	var buf []string
	n := 0
	for _, line := range rows {
		k, e := count(line)
		if e != nil {
			return nil, e
		}
		if n+k > budget && n > 0 {
			parts = append(parts, header+strings.Join(buf, "\n"))
			buf = nil
			n = 0
		}
		buf = append(buf, line)
		n += k + 1
	}
	if len(buf) > 0 {
		parts = append(parts, header+strings.Join(buf, "\n"))
	}
	return parts, nil
}

// Restrict row splitting to an unambiguous table. Preserve caption, notes and
// the original HTML in the sidecar. Never normalize numbers in the source.
func tableUnits(s string, count func(string) (int, error)) ([]string, error) {
	raw := []string{s}
	a := strings.Index(s, "<table")
	b := strings.Index(s, "</table>")
	if a < 0 || b < a || strings.Count(s, "<table") != 1 || strings.Contains(s, "NaN") || strings.Contains(s, "<caption") {
		return raw, nil
	}
	b += len("</table>")
	doc, err := xhtml.Parse(strings.NewReader(s[a:b]))
	if err != nil {
		return nil, err
	}
	var rows, headers []string
	for node := range doc.Descendants() {
		if node.DataAtom != atom.Tbody && node.DataAtom != atom.Thead && node.DataAtom != atom.Tfoot {
			continue
		}
		spans := map[int]tableSpan{}
		for row := node.FirstChild; row != nil; row = row.NextSibling {
			if row.DataAtom != atom.Tr {
				continue
			}
			cells, isHeader, err := readTableRow(row, spans)
			if err != nil || len(cells) == 0 {
				return raw, nil
			}
			for j, x := range cells {
				if x == "NaN" {
					cells[j] = ""
				}
			}
			line := strings.Join(cells, " | ")
			if node.DataAtom == atom.Thead || isHeader && len(rows) == 0 {
				headers = append(headers, line)
			} else {
				rows = append(rows, line)
			}
		}
	}
	if len(rows) == 0 {
		return raw, nil
	}
	prefix := s[:a]
	// V1 often renders only td cells. Carry row zero as context, without
	// inferring column names or recording an invented header.
	if len(headers) == 0 && len(rows) > 1 {
		headers = rows[:1]
		rows = rows[1:]
	}
	if len(headers) > 0 {
		prefix += strings.Join(headers, "\n") + "\n"
	}
	parts, e := groupUnits(rows, prefix, 240, count)
	if e != nil {
		return nil, e
	}
	parts[len(parts)-1] += s[b:]
	return parts, nil
}

func (r *runner) structured(in []json.RawMessage) ([]piece, []r9.Block, error) {
	var blocks []r9.Block
	for _, v := range in {
		var b r9.Block
		d := json.NewDecoder(strings.NewReader(string(v)))
		d.UseNumber()
		if e := d.Decode(&b); e != nil {
			return nil, nil, e
		}
		if strings.TrimSpace(b["text"].(string)) != "" {
			blocks = append(blocks, b)
		}
	}
	result, e := r9.Clean(blocks)
	if e != nil {
		return nil, nil, e
	}
	return r.makePieces(result.Cleaned)
}

func (r *runner) makePieces(cleaned []r9.Block) ([]piece, []r9.Block, error) {
	var e error
	var out []piece
	var prev, title string
	var prevID, titleID, lastPage int
	for _, block := range cleaned {
		kind := block["type"].(string)
		id, _ := block["source_index"].(json.Number).Int64()
		pg, _ := block["page_number"].(json.Number).Int64()
		if lastPage != int(pg) {
			prev = ""
			title = ""
		}
		lastPage = int(pg)
		s := strings.ReplaceAll(block["text"].(string), "\uFFFD", " ")
		if strings.TrimSpace(s) == "" {
			continue
		}
		units := []string{s}
		prefix := ""
		var contextIDs []int
		switch kind {
		case "title":
			title = s
			titleID = int(id)
			prev = ""
		case "list":
			// Segment only the cleaned text. Original items can contain R9 removals.
			units, e = groupUnits(strings.Split(s, "\n"), "", 108, r.codec.Count)
		case "table":
			units, e = tableUnits(s, r.codec.Count)
		case "equation", "image":
			if title != "" && len([]rune(title)) <= 180 {
				prefix += title + "\n"
				contextIDs = append(contextIDs, titleID)
			}
			if prev != "" {
				a := []rune(prev)
				prefix += string(a[max(0, len(a)-220):]) + "\n"
				contextIDs = append(contextIDs, prevID)
			}
		}
		if e != nil {
			return nil, nil, e
		}
		for _, u := range units {
			var safe []string
			if e = appendBounded(u, r.codec.Count, &safe); e != nil {
				return nil, nil, e
			}
			for _, p := range safe {
				part := piece{Body: p, Kind: kind, Source: int(id), Page: int(pg), Text: p}
				if (kind == "text" || kind == "title" || kind == "footer" || kind == "header") && len(out) > 0 {
					tail := out[len(out)-1]
					if tail.Page == int(pg) && (tail.Kind == "text" || tail.Kind == "title" || tail.Kind == "header" || tail.Kind == "footer") {
						n, err := r.codec.Count(tail.Text)
						if err != nil {
							return nil, nil, err
						}
						if n < 15 || kind == "footer" {
							joined := tail.Text + " " + p
							size, err := r.codec.Count(joined)
							if err != nil {
								return nil, nil, err
							}
							if size <= maxInputTokens {
								part.Text = joined
								part.Body = joined
								part.Context = append(tail.Context, tail.Source)
								out = out[:len(out)-1]
							}
						}
					}
				}
				if prefix != "" {
					n, e := r.codec.Count(prefix + p)
					if e != nil {
						return nil, nil, e
					}
					if n <= maxInputTokens {
						part.Snippet = prefix + p
						part.Context = contextIDs
					}
				}
				out = append(out, part)
			}
		}
		if kind == "text" {
			prev = s
			prevID = int(id)
		} else {
			prev = ""
		}
	}
	return out, cleaned, nil
}

func TestTableContext(t *testing.T) {
	table := "title\n<table><tr><td>field</td></tr><tr><td>one</td></tr><tr><td>two</td></tr></table>\nnotes"
	parts, err := tableUnits(table, func(string) (int, error) { return 180, nil })
	if err != nil || len(parts) != 2 || parts[0] != "title\nfield\none" || parts[1] != "title\nfield\ntwo\nnotes" {
		t.Fatal("table boundary")
	}
}

func TestStructureBoundaries(t *testing.T) {
	codec, err := tokenizer.Get(tokenizer.Cl100kBase)
	if err != nil {
		t.Fatal(err)
	}
	r := runner{codec: codec}
	rows := []r9.Block{
		{"type": "title", "page_number": json.Number("1"), "source_index": json.Number("0"), "text": "Section"},
		{"type": "text", "page_number": json.Number("1"), "source_index": json.Number("1"), "text": "Evidence"},
		{"type": "equation", "page_number": json.Number("1"), "source_index": json.Number("2"), "text": "a=b"},
		{"type": "image", "page_number": json.Number("2"), "source_index": json.Number("3"), "text": "Next"},
		{"type": "list", "page_number": json.Number("2"), "source_index": json.Number("4"), "text": "safe", "items": []string{"removed"}},
	}
	got, _, err := r.makePieces(rows)
	if err != nil || len(got) != 4 || got[1].Text != "a=b" || got[1].Snippet != "Section\nEvidence\na=b" || got[2].Snippet != "" || got[3].Text != "safe" {
		t.Fatal("context leak")
	}
}

func TestCompareOffline(t *testing.T) {
	d := os.Getenv("SCI_LAB")
	if d == "" {
		t.Skip("requires private local receipts")
	}
	codec, e := tokenizer.Get(tokenizer.Cl100kBase)
	if e != nil {
		t.Fatal(e)
	}
	r := runner{codec: codec}
	for _, set := range []string{"raw", "long", "hold"} {
		if v := os.Getenv("SCI_SAMPLE"); v != "" && v != set {
			continue
		}
		input, e := os.ReadFile(d + "/" + set + "4.4.6")
		if e != nil {
			t.Fatal(e)
		}
		var data []sample
		if json.Unmarshal(input, &data) != nil {
			t.Fatal("input")
		}
		rows := make([]comparison, len(data))
		rounds := 4
		if set == "hold" {
			rounds = 1
		}
		for round := 0; round < rounds; round++ {
			for phase := 0; phase < 2; phase++ {
				useNew := (round+phase)%2 == 1
				started := time.Now()
				for i, x := range data {
					row := &rows[i]
					row.I = x.I
					if useNew {
						row.New, row.Kept, e = r.structured(x.S)
					} else {
						var p parserResponse
						p.Result.Chunks = x.A
						row.Old, e = r.clean(context.Background(), p)
					}
					if e != nil {
						t.Fatalf("case %d phase %v: %T", x.I, useNew, e)
					}
				}
				fmt.Println(set, round, useNew, time.Since(started).Milliseconds())
			}
			if round == 0 {
				b, err := json.Marshal(rows)
				if err != nil || os.WriteFile(d+"/"+set+".result", b, 0600) != nil {
					t.Fatal("output")
				}
				for i, x := range data {
					if len(x.A) == 0 {
						t.Fatal("missing input")
					}
					var p parserResponse
					p.Result.Chunks = x.B
					ys, e := r.clean(context.Background(), p)
					if e != nil || hashPieces(ys) != hashPieces(rows[i].Old) {
						t.Fatalf("version mismatch %d", i)
					}
				}
			}
		}
	}
}
func hashPieces(parts []string) string {
	h := sha256.New()
	for _, x := range parts {
		fmt.Fprintf(h, "%d:%s", len(x), x)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
