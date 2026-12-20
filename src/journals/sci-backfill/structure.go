package main

import (
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"strings"
)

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
