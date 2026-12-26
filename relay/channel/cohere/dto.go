package cohere

import "github.com/QuantumNous/new-api/relaykit/dto"

type CohereRequest struct {
	Model      string          `json:"model"`
	Messages   []CohereMessage `json:"messages"`
	Stream     bool            `json:"stream"`
	MaxTokens  uint            `json:"max_tokens"`
	SafetyMode string          `json:"safety_mode,omitempty"`
}

type CohereMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type CohereResponse struct {
	ID           string                `json:"id"`
	FinishReason string                `json:"finish_reason,omitempty"`
	Message      CohereResponseMessage `json:"message"`
	Usage        CohereUsage           `json:"usage"`
}

type CohereResponseMessage struct {
	Role    string                  `json:"role"`
	Content []CohereResponseContent `json:"content"`
}

type CohereResponseContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type CohereStreamEvent struct {
	Type         string             `json:"type"`
	ID           string             `json:"id,omitempty"`
	Delta        *CohereStreamDelta `json:"delta,omitempty"`
	Message      string             `json:"message,omitempty"`
	FinishReason string             `json:"finish_reason,omitempty"`
}

type CohereStreamDelta struct {
	FinishReason string                    `json:"finish_reason,omitempty"`
	Error        string                    `json:"error,omitempty"`
	Message      *CohereStreamDeltaMessage `json:"message,omitempty"`
	Usage        *CohereUsage              `json:"usage,omitempty"`
}

type CohereStreamDeltaMessage struct {
	Role    string                    `json:"role,omitempty"`
	Content *CohereStreamDeltaContent `json:"content,omitempty"`
}

type CohereStreamDeltaContent struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
}

type CohereRerankRequest struct {
	Documents       []any  `json:"documents"`
	Query           string `json:"query"`
	Model           string `json:"model"`
	TopN            int    `json:"top_n"`
	ReturnDocuments bool   `json:"return_documents"`
}

type CohereRerankResponseResult struct {
	Results []dto.RerankResponseResult `json:"results"`
	Meta    CohereMeta                 `json:"meta"`
}

type CohereUsage struct {
	BilledUnits CohereBilledUnits `json:"billed_units"`
	Tokens      CohereTokens      `json:"tokens"`
}

type CohereMeta struct {
	BilledUnits CohereBilledUnits `json:"billed_units"`
}

type CohereBilledUnits struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type CohereTokens struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}
