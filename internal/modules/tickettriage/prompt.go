package tickettriage

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"

	json "encoding/json/v2"
)

//go:embed prompt.txt
var systemPrompt string

// answerSchema is the JSON Schema of the answer. It names every value that
// parseAnswer accepts, so that the model cannot choose another.
var answerSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"topic", "action", "missing", "language", "summary"},
	"properties": map[string]any{
		"topic":    map[string]any{"type": "string", "enum": topics},
		"action":   map[string]any{"type": "string", "enum": actions},
		"missing":  map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": missingDetails}},
		"language": map[string]any{"type": "string", "enum": languages},
		"summary":  map[string]any{"type": "string"},
	},
}

// promptVersion tells judgements made with different instructions apart. It
// changes by itself with the prompt or the schema.
var promptVersion = func() string {
	schema, err := json.Marshal(answerSchema, json.Deterministic(true))
	if err != nil {
		panic(err) // the schema above is no JSON
	}
	sum := sha256.Sum256(append([]byte(systemPrompt), schema...))
	return hex.EncodeToString(sum[:6])
}()

// ticketText is what the person wrote.
type ticketText struct {
	Category string `json:"category"`
	Subject  string `json:"subject"`
	Message  string `json:"message"`
}

// maxSentRunes bounds each text that is sent. The limits of a ticket are lower,
// but characters can become several when they are normalized.
const maxSentRunes = 4000

// prompt returns the ticket as it is sent: redacted, and as the values of a JSON
// object, which no text can leave.
func (t ticketText) prompt() (string, error) {
	sent := ticketText{
		Category: firstRunes(redactText(t.Category), maxSentRunes),
		Subject:  firstRunes(redactText(t.Subject), maxSentRunes),
		Message:  firstRunes(redactText(t.Message), maxSentRunes),
	}
	encoded, err := json.Marshal(sent)
	return string(encoded), err
}

func firstRunes(text string, limit int) string {
	runes := 0
	for i := range text {
		if runes == limit {
			return text[:i]
		}
		runes++
	}
	return text
}
