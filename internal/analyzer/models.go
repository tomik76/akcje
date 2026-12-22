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

// ModelOption represents one selectable Gemini model ID, label, and supported thinking levels.
type ModelOption struct {
	ID              string   `json:"id"`
	Label           string   `json:"label"`
	ThinkingLevels  []string `json:"thinking_levels,omitempty"`
	DefaultThinking string   `json:"default_thinking,omitempty"`
}

// FallbackTarget describes a model and its highest valid thinking level for interactive fallback.
type FallbackTarget struct {
	Model         string
	ThinkingLevel string
}

// FallbackChain defines the user-requested fallback order with highest thinking levels:
// gemini-helium@xhigh -> gemini-4-hydrogen@xhigh -> gemini-3.8-flash@high -> gemini-3.5-flash-lite@high.
func FallbackChain() []FallbackTarget {
	return []FallbackTarget{
		{Model: "gemini-helium", ThinkingLevel: "XHIGH"},
		{Model: "gemini-4-hydrogen", ThinkingLevel: "XHIGH"},
		{Model: "gemini-3.8-flash", ThinkingLevel: "HIGH"},
		{Model: "gemini-3.5-flash-lite", ThinkingLevel: "HIGH"},
	}
}

// NextFallback returns the next untried model after currentModel along FallbackChain.
func NextFallback(currentModel string, tried map[string]bool) (FallbackTarget, bool) {
	chain := FallbackChain()
	low := strings.ToLower(strings.TrimSpace(currentModel))
	startIdx := 0
	for i, item := range chain {
		if strings.HasPrefix(low, item.Model) || (item.Model == "gemini-helium" && strings.HasPrefix(low, "gemini-4-helium")) {
			startIdx = i + 1
			break
		}
	}
	for i := startIdx; i < len(chain); i++ {
		if !tried[chain[i].Model] {
			return chain[i], true
		}
	}
	return FallbackTarget{}, false
}

// ThinkingSpecForModel returns the valid thinkingLevel values and server default
// for a given Gemini model ID (nil slice means do not send thinkingConfig).
func ThinkingSpecForModel(modelID string) ([]string, string) {
	low := strings.ToLower(strings.TrimSpace(modelID))
	switch {
	case strings.HasPrefix(low, "gemini-helium"), strings.HasPrefix(low, "gemini-4-helium"):
		return []string{"MINIMAL", "LOW", "MEDIUM", "HIGH", "XHIGH"}, "HIGH"
	case strings.HasPrefix(low, "gemini-4-carbon"):
		return []string{"LOW", "MEDIUM", "HIGH"}, "MEDIUM"
	case strings.HasPrefix(low, "gemini-4-neon"):
		return []string{"LOW", "MEDIUM", "HIGH", "XHIGH"}, "HIGH"
	case strings.HasPrefix(low, "gemini-4-hydrogen"):
		return []string{"LOW", "MEDIUM", "HIGH", "XHIGH"}, "HIGH"
	case strings.HasPrefix(low, "gemini-3.8-flash"):
		return []string{"LOW", "MEDIUM", "HIGH"}, "MEDIUM"
	case strings.HasPrefix(low, "gemini-3.6-flash"):
		return []string{"MINIMAL", "LOW", "MEDIUM", "HIGH"}, "MEDIUM"
	case strings.HasPrefix(low, "gemini-3.5-flash-lite"):
		return []string{"MINIMAL", "LOW", "MEDIUM", "HIGH"}, "MINIMAL"
	case strings.HasPrefix(low, "gemini-3.1-flash-lite"):
		return []string{"MINIMAL", "LOW", "MEDIUM", "HIGH"}, "MINIMAL"
	case strings.HasPrefix(low, "gemini-3.1-pro"):
		return []string{"LOW", "MEDIUM", "HIGH"}, "HIGH"
	case strings.HasPrefix(low, "gemini-3-flash"):
		return []string{"MINIMAL", "LOW", "MEDIUM", "HIGH"}, "HIGH"
	case strings.HasPrefix(low, "gemini-3-pro"):
		return []string{"LOW", "HIGH"}, "HIGH"
	case strings.HasPrefix(low, "gemini-2.5"):
		return nil, ""
	default:
		return nil, ""
	}
}

// NormalizeThinkingLevel validates requested against modelID's supported levels.
func NormalizeThinkingLevel(modelID, requested string) (sendLevel string, effectiveLabel string) {
	levels, def := ThinkingSpecForModel(modelID)
	if len(levels) == 0 {
		return "", ""
	}
	req := strings.ToUpper(strings.TrimSpace(requested))
	if req == "" || req == "DEFAULT" {
		return "", strings.ToLower(def)
	}
	for _, lv := range levels {
		if lv == req {
			return lv, strings.ToLower(lv)
		}
	}
	return "", strings.ToLower(def)
}

// FormatModelWithThinking formats a model identifier with its effective thinking tier.
func FormatModelWithThinking(modelID, effectiveThinking string) string {
	m := strings.TrimSpace(modelID)
	t := strings.ToLower(strings.TrimSpace(effectiveThinking))
	if t == "" {
		return m
	}
	return fmt.Sprintf("%s@%s", m, t)
}

func makeModelOption(id, label string) ModelOption {
	levels, def := ThinkingSpecForModel(id)
	return ModelOption{
		ID:              id,
		Label:           label,
		ThinkingLevels:  levels,
		DefaultThinking: def,
	}
}

// DefaultModels returns curated live Gemini models as of December 2026.
func DefaultModels() []ModelOption {
	return []ModelOption{
		makeModelOption("gemini-3.5-flash-lite", "gemini-3.5-flash-lite — domyślny, szybki i tani"),
		makeModelOption("gemini-3.8-flash", "gemini-3.8-flash — najnowszy Flash do agentów"),
		makeModelOption("gemini-helium", "gemini-helium — szybki i bardzo dokładny"),
		makeModelOption("gemini-4-hydrogen", "gemini-4-hydrogen — Gemini 4 (testowy)"),
		makeModelOption("gemini-4-neon", "gemini-4-neon — Gemini 4 szybki (płatny)"),
		makeModelOption("gemini-4-carbon", "gemini-4-carbon — Gemini 4 flagowy (płatny)"),
		makeModelOption("gemini-2.5-flash-lite", "gemini-2.5-flash-lite — starszy, najtańszy"),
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
		opts = append(opts, makeModelOption(id, label))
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
