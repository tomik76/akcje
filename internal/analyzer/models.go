package analyzer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ModelOption represents one selectable Gemini model ID and human-readable label.
type ModelOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// DefaultModels returns curated live Gemini models as of December 2026.
func DefaultModels() []ModelOption {
	return []ModelOption{
		{ID: "gemini-3.5-flash-lite", Label: "gemini-3.5-flash-lite — domyślny, szybki i tani"},
		{ID: "gemini-3.8-flash", Label: "gemini-3.8-flash — najnowszy Flash do agentów"},
		{ID: "gemini-4-hydrogen", Label: "gemini-4-hydrogen — Gemini 4 (testowy)"},
		{ID: "gemini-4-neon", Label: "gemini-4-neon — Gemini 4 szybki (płatny)"},
		{ID: "gemini-4-carbon", Label: "gemini-4-carbon — Gemini 4 flagowy (płatny)"},
		{ID: "gemini-2.5-flash-lite", Label: "gemini-2.5-flash-lite — starszy, najtańszy"},
	}
}

type listModelsResp struct {
	Models []struct {
		Name                       string   `json:"name"`
		DisplayName                string   `json:"displayName"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	} `json:"models"`
}

// ListModels fetches generateContent-capable Gemini models visible to apiKey.
func ListModels(ctx context.Context, apiKey string) ([]ModelOption, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return DefaultModels(), fmt.Errorf("brak GEMINI_API_KEY")
	}

	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://generativelanguage.googleapis.com/v1beta/models?pageSize=200", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", key)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch Gemini models: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Gemini models HTTP %d", resp.StatusCode)
	}

	var parsed listModelsResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode models list: %w", err)
	}

	var opts []ModelOption
	for _, m := range parsed.Models {
		if !supportsGenerateContent(m.SupportedGenerationMethods) {
			continue
		}
		id := strings.TrimPrefix(strings.TrimSpace(m.Name), "models/")
		low := strings.ToLower(id)
		if !strings.Contains(low, "gemini") {
			continue
		}
		if isExcludedModel(low) {
			continue
		}
		label := id
		if dn := strings.TrimSpace(m.DisplayName); dn != "" && !strings.EqualFold(dn, id) {
			label = fmt.Sprintf("%s — %s", id, dn)
		}
		opts = append(opts, ModelOption{ID: id, Label: label})
	}

	if len(opts) == 0 {
		return DefaultModels(), nil
	}

	sort.Slice(opts, func(i, j int) bool {
		if opts[i].ID == DefaultModel {
			return true
		}
		if opts[j].ID == DefaultModel {
			return false
		}
		return opts[i].ID < opts[j].ID
	})
	return opts, nil
}

func supportsGenerateContent(methods []string) bool {
	for _, m := range methods {
		if m == "generateContent" {
			return true
		}
	}
	return false
}

func isExcludedModel(lowID string) bool {
	skip := []string{"tts", "live", "image", "embedding", "imagen", "veo", "lyria", "transcribe", "audio", "robotics", "computer-use"}
	for _, tok := range skip {
		if strings.Contains(lowID, tok) {
			return true
		}
	}
	return false
}
