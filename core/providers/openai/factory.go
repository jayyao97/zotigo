package openai

import (
	"errors"
	"os"
	"strings"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/providers"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

const ProviderName = "openai"

func init() {
	providers.Register(ProviderName, providers.WithRetries(providers.WithImageBudget(providers.WithOwnReasoningOnly(New))))
}

// New chooses between the Chat Completions API (/v1/chat/completions)
// and the Responses API (/v1/responses) based on the configured model
// and an optional explicit `mode` override in Params.
//
// Routing rules (in priority order):
//
//  1. `params.mode: "response"` / `"chat"` — explicit user override.
//  2. Model starts with "gpt-5", "o1", "o3", or "o4" — route to
//     Responses API. These are reasoning-first models where the official
//     thinking event stream lives on /v1/responses.
//  3. Everything else — Chat Completions, same as before.
func New(cfg config.ProfileConfig) (providers.Provider, error) {
	maxOutputTokens, err := cfg.EffectiveMaxOutputTokens()
	if err != nil {
		return nil, err
	}
	// Construct the two services directly. NewClient also imports arbitrary
	// OPENAI_CUSTOM_HEADERS, which can carry credentials for a different endpoint.
	opts := []option.RequestOption{option.WithEnvironmentProduction(), option.WithHTTPClient(providers.RequestBudgetHTTPClient()), option.WithMaxRetries(0)}
	if cfg.APIKey == "" {
		cfg.APIKey = os.Getenv("OPENAI_API_KEY")
	}
	if cfg.BaseURL == "" {
		if baseURL, set := os.LookupEnv("OPENAI_BASE_URL"); set {
			if strings.TrimSpace(baseURL) == "" {
				return nil, errors.New("OPENAI_BASE_URL is empty")
			}
			cfg.BaseURL = baseURL
		}
	}
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	if org := os.Getenv("OPENAI_ORG_ID"); org != "" {
		opts = append(opts, option.WithOrganization(org))
	}
	if project := os.Getenv("OPENAI_PROJECT_ID"); project != "" {
		opts = append(opts, option.WithProject(project))
	}

	mode := resolveOpenAIMode(cfg)

	switch mode {
	case "response":
		return &ResponseProvider{
			client:          responses.NewResponseService(opts...),
			model:           cfg.Model,
			reasoningEffort: cfg.ThinkingLevel,
			maxOutputTokens: maxOutputTokens,
		}, nil
	default:
		return &ChatProvider{
			client:          openai.NewChatCompletionService(opts...),
			model:           cfg.Model,
			reasoningEffort: cfg.ThinkingLevel,
			maxOutputTokens: maxOutputTokens,
		}, nil
	}
}

// resolveOpenAIMode picks "chat" or "response". Explicit `mode` config
// wins; otherwise models that require the Responses API are auto-routed.
func resolveOpenAIMode(cfg config.ProfileConfig) string {
	if m, ok := cfg.Params["mode"].(string); ok && m != "" {
		return m
	}
	if modelUsesResponsesAPI(cfg.Model) {
		return "response"
	}
	return "chat"
}

// modelUsesResponsesAPI returns true for OpenAI models whose thinking
// event stream only lives on /v1/responses. The list is intentionally
// prefix-based — new variants in the same family (gpt-5.6-terra, o3-pro,
// etc.) auto-route without code changes.
func modelUsesResponsesAPI(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	for _, prefix := range []string{"gpt-5", "o1", "o3", "o4"} {
		if m == prefix || strings.HasPrefix(m, prefix+"-") || strings.HasPrefix(m, prefix+".") {
			return true
		}
	}
	return false
}
