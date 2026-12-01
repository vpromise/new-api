package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/MoeForge/moego/ojson"
)

type claudeEnvelopeError string

func (e claudeEnvelopeError) Error() string { return string(e) }

func validateClaudeEnvelope(model, messages, maxTokens ojson.Result) error {
	switch {
	case !model.Exists():
		return claudeEnvelopeError("model: Field required")
	case model.Type != ojson.String:
		return claudeEnvelopeError("model: Input should be a valid string")
	case model.String() == "":
		return claudeEnvelopeError("model: String should have at least 1 character")
	case !messages.Exists():
		return claudeEnvelopeError("messages: Field required")
	}
	if maxTokens.Exists() {
		if maxTokens.Type != ojson.Number {
			return claudeEnvelopeError("max_tokens: Input should be a valid integer")
		}
		if maxTokens.Num < 0 {
			return claudeEnvelopeError("max_tokens: must be greater than or equal to 0")
		}
	}
	return nil
}

func invalidClaudeJSON(body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[len(trimmed)-1] == ':' {
		decoder := json.NewDecoder(bytes.NewReader(body))
		for {
			if _, err := decoder.Token(); err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
					return claudeEnvelopeError("The request body is not valid JSON")
				}
				break
			}
		}
		line := bytes.Count(body, []byte{'\n'}) + 1
		column := len(body) - bytes.LastIndexByte(body, '\n') - 1
		return claudeEnvelopeError(fmt.Sprintf("The request body is not valid JSON: EOF while parsing a value at line %d column %d", line, column))
	}
	return claudeEnvelopeError("The request body is not valid JSON")
}
