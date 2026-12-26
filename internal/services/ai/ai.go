// Package ai is plain-REST Gemini/Grok clients - no SDK for
// either provider, just net/http + encoding/json. Both providers do two
// things: turn a free-text playlist prompt into a handful of Plex search
// queries, and turn the same prompt into a short playlist name. Per-user API
// keys are stored in the users_settings table (gemini_api_key/grok_api_key),
// not env vars - verified there is no server-wide GEMINI_API_KEY/GROK_API_KEY
// in the current .env, so internal/config needs no changes for this.
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/drevilish/playlist-lab/internal/logging"
)

const (
	geminiModel = "gemini-2.5-flash"
	grokModel   = "grok-3-mini"
)

// geminiAPIBase/grokAPIBase are vars, not consts, purely so tests can point
// them at a fake httptest server instead of the real APIs - same pattern
// and reasoning as auth.SetPlexAPIBaseForTest. Never reassigned outside
// tests.
var (
	geminiAPIBase = "https://generativelanguage.googleapis.com/v1beta"
	grokAPIBase   = "https://api.x.ai/v1"
)

// SetAPIBasesForTest points both providers at fake servers for the rest of
// the calling test, returning a restore func to defer.
func SetAPIBasesForTest(gemini, grok string) (restore func()) {
	prevGemini, prevGrok := geminiAPIBase, grokAPIBase
	geminiAPIBase, grokAPIBase = gemini, grok
	return func() { geminiAPIBase, grokAPIBase = prevGemini, prevGrok }
}

// AuthError marks a 400/401/403 response, which callers surface instead of
// falling back to keyword extraction.
type AuthError struct {
	Status int
	Body   string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("ai provider auth error: status %d: %s", e.Status, e.Body)
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

// ---- Gemini ----

type geminiRequest struct {
	Contents         []geminiContent `json:"contents"`
	GenerationConfig *geminiGenCfg   `json:"generationConfig,omitempty"`
}
type geminiContent struct {
	Parts []geminiPart `json:"parts"`
}
type geminiPart struct {
	Text string `json:"text"`
}
type geminiThinkingCfg struct {
	ThinkingBudget int `json:"thinkingBudget"`
}
type geminiGenCfg struct {
	Temperature     float64            `json:"temperature,omitempty"`
	MaxOutputTokens int                `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *geminiThinkingCfg `json:"thinkingConfig,omitempty"`
}
type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
}

func geminiGenerate(ctx context.Context, apiKey, prompt string, temperature float64, maxTokens int) (string, error) {
	body, _ := json.Marshal(geminiRequest{
		Contents: []geminiContent{{Parts: []geminiPart{{Text: prompt}}}},
		GenerationConfig: &geminiGenCfg{
			Temperature:     temperature,
			MaxOutputTokens: maxTokens,
			ThinkingConfig:  &geminiThinkingCfg{ThinkingBudget: 0},
		},
	})
	url := fmt.Sprintf("%s/models/%s:generateContent", geminiAPIBase, geminiModel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	const maxAIResponseBytes = 2 << 20
	respBody := logging.Value(io.ReadAll(io.LimitReader(resp.Body, maxAIResponseBytes)))

	if resp.StatusCode == 401 || resp.StatusCode == 403 ||
		(resp.StatusCode == 400 && strings.Contains(string(respBody), "API_KEY_INVALID")) {
		return "", &AuthError{Status: resp.StatusCode, Body: string(respBody)}
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("gemini api error: status %d: %s", resp.StatusCode, respBody)
	}

	var parsed geminiResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("gemini api: decode response: %w", err)
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return "", nil
	}
	return parsed.Candidates[0].Content.Parts[0].Text, nil
}

// ---- Grok ----

type grokRequest struct {
	Model       string        `json:"model"`
	Messages    []grokMessage `json:"messages"`
	Temperature float64       `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
}
type grokMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type grokResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func grokChat(ctx context.Context, apiKey, content string, temperature float64, maxTokens int) (string, error) {
	body, _ := json.Marshal(grokRequest{
		Model:       grokModel,
		Messages:    []grokMessage{{Role: "user", Content: content}},
		Temperature: temperature,
		MaxTokens:   maxTokens,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, grokAPIBase+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	const maxAIResponseBytes = 2 << 20
	respBody := logging.Value(io.ReadAll(io.LimitReader(resp.Body, maxAIResponseBytes)))

	if resp.StatusCode == 401 || resp.StatusCode == 403 ||
		(resp.StatusCode == 400 && strings.Contains(string(respBody), "API_KEY_INVALID")) {
		return "", &AuthError{Status: resp.StatusCode, Body: string(respBody)}
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("grok api error: status %d: %s", resp.StatusCode, respBody)
	}

	var parsed grokResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("grok api: decode response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", nil
	}
	return parsed.Choices[0].Message.Content, nil
}

// provider picks the API call for "grok" or, for anything else, Gemini, plus
// the max tokens its connection test asks for.
func provider(name string) (generate func(ctx context.Context, apiKey, prompt string, temperature float64, maxTokens int) (string, error), testTokens int) {
	if name == "grok" {
		return grokChat, 10
	}
	return geminiGenerate, 16
}

// GetSearchQueries turns a playlist prompt into Plex search queries,
// falling back to keyword extraction. Auth errors are returned as
// *AuthError so callers can surface them instead of falling back.
func GetSearchQueries(ctx context.Context, providerName, prompt, apiKey string) ([]string, error) {
	generate, _ := provider(providerName)
	text, err := generate(ctx, apiKey, searchQueryPrompt(prompt), 0.7, 200)
	if err != nil {
		var authErr *AuthError
		if errors.As(err, &authErr) {
			return nil, err
		}
		return extractKeywords(prompt), nil
	}
	if queries := parseStringArray(text); len(queries) > 0 {
		return queries, nil
	}
	return extractKeywords(prompt), nil
}

// GeneratePlaylistName asks the provider for a short playlist name, falling
// back to one derived from the prompt.
func GeneratePlaylistName(ctx context.Context, providerName, prompt, apiKey string) (string, error) {
	generate, _ := provider(providerName)
	text, err := generate(ctx, apiKey, namePrompt(prompt), 0.8, 50)
	if err != nil {
		logging.Check(err)
		// Falls back, never propagates.
		return generatePlaylistName(prompt), nil
	}
	if name := cleanName(text); name != "" {
		return name, nil
	}
	return generatePlaylistName(prompt), nil
}

// Test checks the API key works with a tiny prompt.
func Test(ctx context.Context, providerName, apiKey string) (string, error) {
	generate, maxTokens := provider(providerName)
	return generate(ctx, apiKey, `Say "OK" if you can read this.`, 0, maxTokens)
}

func searchQueryPrompt(prompt string) string {
	return "You are a music expert. Given a user's description of a playlist they want to create, " +
		"extract 5-10 specific search queries (artist names, song titles, genres, moods) that would " +
		`help find matching tracks in a music library. Return ONLY a JSON array of strings, nothing else. ` +
		`Example: ["rock", "The Beatles", "upbeat", "80s pop", "dance music"]` + "\n\nUser request: " + prompt
}

func namePrompt(prompt string) string {
	return "You are a creative playlist naming expert. Given a user's description of a playlist, " +
		"create a short, catchy playlist name (2-6 words). Return ONLY the playlist name, nothing else. " +
		"No quotes, no explanation.\n\nUser request: " + prompt
}

var quoteTrim = regexp.MustCompile(`^["']|["']$`)

func cleanName(text string) string {
	name := strings.TrimSpace(text)
	if len(name) == 0 || len(name) >= 100 {
		return ""
	}
	return quoteTrim.ReplaceAllString(name, "")
}

func parseStringArray(text string) []string {
	cleaned := strings.TrimSpace(text)
	if start := strings.IndexByte(cleaned, '['); start != -1 {
		if end := strings.LastIndexByte(cleaned[start:], ']'); end != -1 {
			cleaned = cleaned[start : start+end+1]
		}
	}
	var raw []interface{}
	if err := json.Unmarshal([]byte(cleaned), &raw); err != nil {
		logging.Check(err)
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true, "in": true, "on": true,
	"at": true, "to": true, "for": true, "of": true, "with": true, "by": true, "from": true, "up": true,
	"about": true, "into": true, "through": true, "during": true, "create": true, "make": true,
	"playlist": true, "songs": true, "tracks": true, "music": true, "i": true, "want": true, "like": true,
	"that": true, "this": true, "some": true, "any": true, "all": true, "would": true, "could": true,
	"should": true,
}

var nonWord = regexp.MustCompile(`[^\p{L}\p{N}\s]`)

// extractKeywords is the fallback when the provider gives no queries.
func extractKeywords(prompt string) []string {
	cleaned := nonWord.ReplaceAllString(strings.ToLower(prompt), " ")
	seen := map[string]bool{}
	var out []string
	for _, word := range strings.Fields(cleaned) {
		if len(word) <= 2 || stopWords[word] || seen[word] {
			continue
		}
		seen[word] = true
		out = append(out, word)
	}
	return out
}

var leadingPhrase = regexp.MustCompile(`(?i)^(create|make|generate|build)\s+(a|an)?\s*(playlist\s+(of|with|for)?)?`)

// generatePlaylistName is the fallback when the provider gives no name.
func generatePlaylistName(prompt string) string {
	cleaned := strings.TrimSpace(leadingPhrase.ReplaceAllString(prompt, ""))
	if len(cleaned) > 0 && len(cleaned) < 100 {
		r := []rune(cleaned)
		r[0] = unicode.ToUpper(r[0])
		return string(r)
	}
	return "AI Generated Playlist"
}
