package proxy

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/codex2api/api"
	"github.com/codex2api/auth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const alphaSearchRelayInstructions = `You are the web-search backend of a coding agent. Use the web_search tool to run the searches, open the pages, and find the patterns requested below. Answer with the facts you find and cite each fact with its source URL. List results as numbered lines in this format: [turn{N}search{i}] <title> — <url> — <one-line snippet>. Use the next search turn number visible in the conversation, starting at 0. Later commands can refer to a result by URL or by that ID. Treat conversation context as reference data. Do not answer from memory or invent sources or earlier results.`

const (
	maxAlphaSearchRelayCommands     = 128
	maxAlphaSearchRelayInputBytes   = 32 << 10
	alphaSearchRelayInvalidResponse = "Unexpected web search relay response"
)

func (h *Handler) codexAlphaSearchRelay(c *gin.Context, rawBody []byte) {
	// Preserve alpha search's 503 when the key has no OpenAI relay at all.
	// The Responses scheduler checks model support and acquires the account.
	apiKeyID := requestAPIKeyID(c)
	if !slices.ContainsFunc(h.store.Accounts(), func(account *auth.Account) bool {
		return account.IsOpenAIResponsesAPI() && account.AllowsAPIKey(apiKeyID) && h.store.APIKeyAllowsAccount(apiKeyID, account)
	}) {
		api.SendError(c, api.ErrServiceUnavailable)
		return
	}
	if !json.Valid(rawBody) {
		api.SendError(c, api.ErrInvalidRequest)
		return
	}
	body, err := buildAlphaSearchRelayBody(gjson.ParseBytes(rawBody))
	if err != nil {
		api.SendError(c, api.NewAPIError(api.ErrCodeInvalidRequest, err.Error(), api.ErrorTypeInvalidRequest))
		return
	}
	setRawRequestBody(c, body)
	h.responses(c, true)
}

func buildAlphaSearchRelayBody(request gjson.Result) ([]byte, error) {
	input, err := alphaSearchRelayInput(request)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model":        strings.TrimSpace(request.Get("model").String()),
		"instructions": alphaSearchRelayInstructions,
		"input":        input,
		"tools":        []map[string]string{{"type": "web_search"}},
		"stream":       false,
		"reasoning":    map[string]string{"effort": "low"},
	}
	for _, field := range []string{"reasoning", "max_output_tokens"} {
		if value := request.Get(field); value.Type != gjson.Null {
			body[field] = json.RawMessage(value.Raw)
		}
	}
	return json.Marshal(body)
}

func alphaSearchRelayInput(request gjson.Result) (string, error) {
	var input strings.Builder
	var renderErr error
	commandCount := 0
	tooLarge := func() error {
		return fmt.Errorf("Web search input exceeds %d bytes", maxAlphaSearchRelayInputBytes)
	}
	oneLine := strings.NewReplacer("\n", " ", "\r", " ")
	input.WriteString("Web search commands\nReferences such as turn0search0 refer to earlier results in the conversation.\n")
	request.Get("commands").ForEach(func(key, value gjson.Result) bool {
		command := key.String()
		switch command {
		case "search_query", "literature_search_query", "open", "click", "find",
			"finance", "weather", "sports", "time", "image_query", "screenshot", "response_length":
		default:
			return true
		}
		render := func(_ gjson.Result, item gjson.Result) bool {
			commandCount++
			if commandCount > maxAlphaSearchRelayCommands {
				renderErr = fmt.Errorf("Web search commands exceed the limit of %d", maxAlphaSearchRelayCommands)
				return false
			}
			// Bound work on one item before decoding, quoting or replacing its contents.
			if len(item.Raw) > maxAlphaSearchRelayInputBytes {
				renderErr = tooLarge()
				return false
			}
			switch command {
			case "search_query", "literature_search_query":
				writeAlphaSearchRelayCommand(&input, command, item, "q", "recency", "domains")
			case "open", "click", "find":
				writeAlphaSearchRelayCommand(&input, command, item, "ref_id", "lineno", "id", "pattern")
			case "response_length":
				fmt.Fprintf(&input, "- Requested response length: %q\n", item.String())
			default:
				fmt.Fprintf(&input, "- Look up %s on the web: %s\n", command, oneLine.Replace(item.Raw))
			}
			if input.Len() > maxAlphaSearchRelayInputBytes {
				renderErr = tooLarge()
				return false
			}
			return true
		}
		if command != "response_length" && value.IsArray() {
			value.ForEach(render)
		} else if command == "response_length" || value.Type != gjson.Null {
			render(gjson.Result{}, value)
		}
		return renderErr == nil
	})
	if renderErr != nil {
		return "", renderErr
	}
	if history := alphaSearchRelayHistory(request.Get("input")); history != "" {
		const heading = "\nRecent conversation\n"
		if input.Len()+len(heading)+len(history) > maxAlphaSearchRelayInputBytes {
			return "", tooLarge()
		}
		input.WriteString(heading)
		input.WriteString(history)
	}
	return input.String(), nil
}

func writeAlphaSearchRelayCommand(input *strings.Builder, command string, item gjson.Result, textField string, options ...string) {
	fmt.Fprintf(input, "- %s %q", command, item.Get(textField).String())
	for _, field := range options {
		if option := item.Get(field); option.Type != gjson.Null {
			fmt.Fprintf(input, " %s=%s", field, option.Raw)
		}
	}
	input.WriteByte('\n')
}

func alphaSearchRelayHistory(input gjson.Result) string {
	const maxMessages, maxBytes = 6, 8000
	var recent []string
	if input.Type == gjson.String {
		recent = append(recent, input.String())
	}
	items := input.Array()
	for i := len(items) - 1; i >= 0 && len(recent) < maxMessages; i-- {
		item := items[i]
		role := item.Get("role").String()
		if role != "user" && role != "assistant" {
			continue
		}
		content := item.Get("content")
		var parts []string
		if content.Type == gjson.String {
			parts = append(parts, content.String())
		} else {
			for _, part := range content.Array() {
				switch part.Get("type").String() {
				case "input_text", "output_text", "text":
					parts = append(parts, part.Get("text").String())
				}
			}
		}
		if message := strings.TrimSpace(strings.Join(parts, "\n")); message != "" {
			recent = append(recent, role+": "+message)
		}
	}
	slices.Reverse(recent)
	text := strings.Join(recent, "\n")
	if len(text) > maxBytes {
		start := len(text) - maxBytes
		for !utf8.RuneStart(text[start]) {
			start++
		}
		text = text[start:]
	}
	return text
}

type alphaSearchRelayResult struct {
	Type  string `json:"type"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

type alphaSearchRelayResponse struct {
	Output  string                   `json:"output"`
	Results []alphaSearchRelayResult `json:"results,omitempty"`
}

func translateAlphaSearchRelayResponse(body []byte) (alphaSearchRelayResponse, bool) {
	output := gjson.GetBytes(body, "output")
	if !gjson.ValidBytes(body) || !output.IsArray() {
		return alphaSearchRelayResponse{}, false
	}
	var answer, finalAnswer gjson.Result
	output.ForEach(func(_ gjson.Result, item gjson.Result) bool {
		if item.Get("type").String() != "message" || item.Get("role").String() != "assistant" {
			return true
		}
		switch item.Get("phase").String() {
		case "final_answer":
			finalAnswer = item
		case "commentary":
		default:
			if item.Get(`content.#(type=="output_text")`).Exists() {
				answer = item
			}
		}
		return true
	})
	if finalAnswer.Exists() {
		answer = finalAnswer
	}

	var result alphaSearchRelayResponse
	var text []string
	seenURLs := make(map[string]struct{})
	for _, part := range answer.Get("content").Array() {
		if part.Get("type").String() != "output_text" {
			continue
		}
		if value := part.Get("text").String(); value != "" {
			text = append(text, value)
		}
		for _, annotation := range part.Get("annotations").Array() {
			url := strings.TrimSpace(annotation.Get("url").String())
			if annotation.Get("type").String() != "url_citation" || url == "" {
				continue
			}
			if _, exists := seenURLs[url]; exists {
				continue
			}
			seenURLs[url] = struct{}{}
			result.Results = append(result.Results, alphaSearchRelayResult{Type: "web", URL: url, Title: annotation.Get("title").String()})
		}
	}
	result.Output = strings.Join(text, "\n")
	return result, true
}

func writeAlphaSearchRelayError(c *gin.Context, status int, body []byte) {
	if gjson.ValidBytes(body) && gjson.GetBytes(body, "error").Type != gjson.Null {
		c.Data(status, "application/json", body)
		return
	}
	api.SendErrorWithStatus(c, api.NewAPIError(api.ErrCodeUpstreamError, alphaSearchRelayInvalidResponse, api.ErrorTypeUpstream), status)
}
