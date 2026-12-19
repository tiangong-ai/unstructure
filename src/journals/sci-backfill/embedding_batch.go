package main

import (
	"errors"
	"strings"
)

const maxInputTokens = 8192

func embeddingBatch(docs []metadata, count func(string) (int, error)) ([]string, error) {
	const maxInputs = 1000
	const maxRequestTokens = 300000

	input := make([]string, 0, min(len(docs), maxInputs))
	total := 0
	for _, doc := range docs[:min(len(docs), maxInputs)] {
		text := strings.ReplaceAll(strings.ReplaceAll(doc.Text, "\n\n", " "), "\n", " ")
		n, err := count(text)
		// Flattening HTML newlines can increase token count. Reuse the
		// exact indexed chunk in that case, keeping one vector per ID.
		if err == nil && n > maxInputTokens && text != doc.Text {
			text = doc.Text
			n, err = count(text)
		}
		if err != nil {
			return nil, err
		}
		if n < 1 || n > maxInputTokens {
			return nil, errors.New("embedding input outside model token limits")
		}
		if total+n > maxRequestTokens {
			break
		}
		input = append(input, text)
		total += n
	}
	return input, nil
}
