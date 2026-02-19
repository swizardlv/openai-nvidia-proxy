package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type fileConfig struct {
	NvidiaURL   string   `json:"nvidia_url"`
	NvidiaKey   string   `json:"nvidia_key"`   // deprecated: use nvidia_keys
	NvidiaKeys  []string `json:"nvidia_keys"`  // support multiple keys for rotation
	KeyRotation string   `json:"key_rotation"` // round_robin, random, least_used (default: round_robin)
}

type serverConfig struct {
	addr           string
	upstreamURL    string
	providerAPIKey string
	serverAPIKey   string
	timeout        time.Duration
	logBodyMax     int
	logStreamPreviewMax int
	keys           *keyManager
}

type keyManager struct {
	keys       []string
	rotation   string
	currentIdx atomic.Int64
	keyStats   []*keyStat // for least_used strategy
	statsMu    sync.RWMutex
}

type keyStat struct {
	inUse      atomic.Int64
	lastUsed   atomic.Int64 // timestamp
}

func newKeyManager(keys []string, rotation string) *keyManager {
	if len(keys) == 0 {
		return nil
	}
	km := &keyManager{
		keys:     keys,
		rotation: rotation,
		keyStats: make([]*keyStat, len(keys)),
	}
	for i := range km.keyStats {
		km.keyStats[i] = &keyStat{}
	}
	return km
}

func (km *keyManager) getNextKey() string {
	if km == nil || len(km.keys) == 0 {
		return ""
	}

	switch km.rotation {
	case "random":
		idx := rand.Intn(len(km.keys))
		return km.keys[idx]
	case "least_used":
		km.statsMu.Lock()
		defer km.statsMu.Unlock()
		var bestIdx int
		bestInUse := km.keyStats[0].inUse.Load()
		for i := 1; i < len(km.keyStats); i++ {
			inUse := km.keyStats[i].inUse.Load()
			if inUse < bestInUse {
				bestInUse = inUse
				bestIdx = i
			} else if inUse == bestInUse {
				// If tie, choose the one used least recently
				if km.keyStats[i].lastUsed.Load() < km.keyStats[bestIdx].lastUsed.Load() {
					bestIdx = i
				}
			}
		}
		km.keyStats[bestIdx].inUse.Add(1)
		km.keyStats[bestIdx].lastUsed.Store(time.Now().Unix())
		return km.keys[bestIdx]
	default: // round_robin
		idx := km.currentIdx.Add(1) % int64(len(km.keys))
		return km.keys[idx]
	}
}

func (km *keyManager) getKeyCount() int {
	if km == nil {
		return 0
	}
	return len(km.keys)
}

func (km *keyManager) releaseKey(idx int) {
	if km != nil && km.rotation == "least_used" && idx >= 0 && idx < len(km.keyStats) {
		km.keyStats[idx].inUse.Add(-1)
	}
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	mux := http.NewServeMux()

	// OpenAI Chat Completions API endpoint
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		handleChatCompletions(w, r, cfg)
	})

	// Models endpoint (for compatibility)
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		handleModels(w, r, cfg)
	})

	// Health check endpoint
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "openai-nvidia-proxy",
			"health":  "ok",
		})
	})

	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      0, // allow streaming
		IdleTimeout:       60 * time.Second,
	}

	log.Printf("listening on %s", cfg.addr)
	log.Printf("upstream: %s", cfg.upstreamURL)
	if cfg.keys != nil {
		log.Printf("using %d api key(s) with rotation: %s", cfg.keys.getKeyCount(), cfg.keys.rotation)
	}
	if cfg.serverAPIKey != "" {
		log.Printf("inbound auth: enabled")
	} else {
		log.Printf("inbound auth: disabled (SERVER_API_KEY not set)")
	}
	log.Fatal(srv.ListenAndServe())
}

func loadConfig() (*serverConfig, error) {
	fc, err := loadFileConfig(strings.TrimSpace(envOr("CONFIG_PATH", "config.json")))
	if err != nil {
		return nil, err
	}

	addr := strings.TrimSpace(envOr("ADDR", ":3001"))
	upstreamURL := strings.TrimSpace(envOr("UPSTREAM_URL", fc.NvidiaURL))
	serverAPIKey := strings.TrimSpace(envOr("SERVER_API_KEY", ""))

	// Handle multiple keys with rotation
	var keys []string
	keyRotation := strings.TrimSpace(envOr("KEY_ROTATION", fc.KeyRotation))
	if keyRotation == "" {
		keyRotation = "round_robin"
	}

	// Priority: PROVIDER_API_KEYS env > PROVIDER_API_KEY env > nvidia_keys config > nvidia_key config
	if envKeys := strings.TrimSpace(os.Getenv("PROVIDER_API_KEYS")); envKeys != "" {
		// Parse comma-separated keys
		splitKeys := strings.Split(envKeys, ",")
		for _, k := range splitKeys {
			if k = strings.TrimSpace(k); k != "" {
				keys = append(keys, k)
			}
		}
	} else if envKey := strings.TrimSpace(envOr("PROVIDER_API_KEY", "")); envKey != "" {
		keys = append(keys, envKey)
	} else if len(fc.NvidiaKeys) > 0 {
		keys = fc.NvidiaKeys
	} else if fc.NvidiaKey != "" {
		keys = append(keys, fc.NvidiaKey)
	}

	if len(keys) == 0 {
		return nil, errors.New("missing nvidia_key or nvidia_keys in config.json (or PROVIDER_API_KEY/PROVIDER_API_KEYS env)")
	}

	timeout := 5 * time.Minute
	if raw := strings.TrimSpace(envOr("UPSTREAM_TIMEOUT_SECONDS", "")); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			return nil, fmt.Errorf("invalid UPSTREAM_TIMEOUT_SECONDS: %q", raw)
		}
		timeout = time.Duration(seconds) * time.Second
	}

	logBodyMax := 4096
	if raw := strings.TrimSpace(envOr("LOG_BODY_MAX_CHARS", "")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid LOG_BODY_MAX_CHARS: %q", raw)
		}
		logBodyMax = n
	}

	logStreamPreviewMax := 256
	if raw := strings.TrimSpace(envOr("LOG_STREAM_TEXT_PREVIEW_CHARS", "")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid LOG_STREAM_TEXT_PREVIEW_CHARS: %q", raw)
		}
		logStreamPreviewMax = n
	}

	if upstreamURL == "" {
		return nil, errors.New("missing nvidia_url in config.json (or UPSTREAM_URL)")
	}

	// Validate key rotation strategy
	switch keyRotation {
	case "round_robin", "random", "least_used":
		// valid
	default:
		return nil, fmt.Errorf("invalid key_rotation: %q (must be: round_robin, random, or least_used)", keyRotation)
	}

	return &serverConfig{
		addr:           addr,
		upstreamURL:    upstreamURL,
		providerAPIKey: keys[0], // fallback for compatibility
		serverAPIKey:   serverAPIKey,
		timeout:        timeout,
		logBodyMax:     logBodyMax,
		logStreamPreviewMax: logStreamPreviewMax,
		keys:           newKeyManager(keys, keyRotation),
	}, nil
}

func loadFileConfig(path string) (*fileConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var fc fileConfig
	if err := json.Unmarshal(b, &fc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &fc, nil
}

func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

// OpenAI request/response types

type openaiChatCompletionRequest struct {
	Model       string        `json:"model"`
	Messages    []any         `json:"messages"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature any           `json:"temperature,omitempty"`
	Stream      bool          `json:"stream,omitempty"`
	Tools       []any         `json:"tools,omitempty"`
	ToolChoice  any           `json:"tool_choice,omitempty"`
	TopP        any           `json:"top_p,omitempty"`
	FrequencyPenalty any       `json:"frequency_penalty,omitempty"`
	PresencePenalty any        `json:"presence_penalty,omitempty"`
	Stop        any           `json:"stop,omitempty"`
	N           int           `json:"n,omitempty"`
}

func handleChatCompletions(w http.ResponseWriter, r *http.Request, cfg *serverConfig) {
	reqID := fmt.Sprintf("req_%d", time.Now().UnixNano())
	if cfg.serverAPIKey != "" && !checkInboundAuth(r, cfg.serverAPIKey) {
		log.Printf("[%s] inbound unauthorized", reqID)
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var openaiReq openaiChatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&openaiReq); err != nil {
		log.Printf("[%s] invalid inbound json: %v", reqID, err)
		writeJSONError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	if strings.TrimSpace(openaiReq.Model) == "" {
		log.Printf("[%s] missing model", reqID)
		writeJSONError(w, http.StatusBadRequest, "missing_model")
		return
	}
	if openaiReq.MaxTokens == 0 {
		// Default max_tokens if not specified
		openaiReq.MaxTokens = 1024
	}

	logForwardedRequest(reqID, cfg, openaiReq)

	if openaiReq.Stream {
		if err := proxyStream(w, r, cfg, reqID, openaiReq); err != nil {
			log.Printf("[%s] stream proxy error: %v", reqID, err)
		}
		return
	}

	respBody, resp, err := doUpstreamJSON(r.Context(), cfg, openaiReq)
	if err != nil {
		log.Printf("[%s] upstream request failed: %v", reqID, err)
		writeJSONError(w, http.StatusBadGateway, "upstream_request_failed")
		return
	}
	defer resp.Body.Close()
	log.Printf("[%s] upstream status=%d", reqID, resp.StatusCode)

	// Pass through the response as-is
	w.Header().Set("Content-Type", "application/json")
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		w.WriteHeader(resp.StatusCode)
	} else {
		w.WriteHeader(resp.StatusCode)
	}
	_, _ = w.Write(respBody)
	logForwardedUpstreamBody(reqID, cfg, respBody)
}

func handleModels(w http.ResponseWriter, r *http.Request, cfg *serverConfig) {
	// Return a simple models response for compatibility
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data": []map[string]any{
			{"id": "z-ai/glm4.7", "object": "model", "owned_by": "z-ai"},
			{"id": "z-ai/glm5", "object": "model", "owned_by": "z-ai"},
			{"id": "moonshotai/kimi-k2.5", "object": "model", "owned_by": "moonshotai"},
			{"id": "minimaxai/minimax-m2.1", "object": "model", "owned_by": "minimaxai"},
		},
	})
}

func checkInboundAuth(r *http.Request, expected string) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		got := strings.TrimSpace(auth[len("bearer "):])
		return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
	}
	if got := strings.TrimSpace(r.Header.Get("x-api-key")); got != "" {
		return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
	}
	return false
}

func doUpstreamJSON(ctx context.Context, cfg *serverConfig, openaiReq openaiChatCompletionRequest) ([]byte, *http.Response, error) {
	var lastErr error

	for attempt := 0; attempt < 5; attempt++ {
		apiKey := cfg.providerAPIKey
		keyIdx := -1

		if cfg.keys != nil {
			apiKey = cfg.keys.getNextKey()
			// Find key index for least_used release
			for i, k := range cfg.keys.keys {
				if k == apiKey {
					keyIdx = i
					break
				}
			}
		}

		bodyBytes, err := json.Marshal(openaiReq)
		if err != nil {
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			return nil, nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.upstreamURL, bytes.NewReader(bodyBytes))
		if err != nil {
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			return nil, nil, err
		}

		// Copy original request headers
		for k, vv := range map[string][]string{"Content-Type": {"application/json"}} {
			for _, v := range vv {
				req.Header.Add(k, v)
			}
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)

		client := &http.Client{Timeout: cfg.timeout}
		resp, err := client.Do(req)
		if err != nil {
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			lastErr = err
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			resp.Body.Close()
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			return nil, nil, err
		}
		_ = resp.Body.Close()
		// Re-wrap body so caller can optionally read again after status checks.
		resp.Body = io.NopCloser(bytes.NewReader(respBody))

		// Check for 429 (Rate Limit) error
		if resp.StatusCode == 429 {
			lastErr = fmt.Errorf("rate limited (429) on attempt %d, trying next key", attempt+1)
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			// If we have more keys available, try next
			if cfg.keys != nil && len(cfg.keys.keys) > 1 {
				time.Sleep(time.Duration(100+attempt*100) * time.Millisecond) // exponential backoff
				continue
			}
			// If only one key, wait longer and retry
			time.Sleep(time.Duration(1+attempt) * time.Second)
			continue
		}

		// Success or other error, return as-is
		return respBody, resp, nil
	}

	// All attempts failed
	return nil, nil, fmt.Errorf("upstream request failed after 5 attempts: %w", lastErr)
}

type openaiChatCompletionChunk struct {
	Model  string `json:"model,omitempty"`
	Choices []struct {
		Index   int `json:"index,omitempty"`
		Delta   struct {
			Content   *string `json:"content,omitempty"`
			Role      *string `json:"role,omitempty"`
			ToolCalls []struct {
				Index    int    `json:"index,omitempty"`
				ID       string `json:"id,omitempty"`
				Type     string `json:"type,omitempty"`
				Function struct {
					Name      string `json:"name,omitempty"`
					Arguments string `json:"arguments,omitempty"`
				} `json:"function,omitempty"`
			} `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason,omitempty"`
	} `json:"choices"`
}

func proxyStream(w http.ResponseWriter, r *http.Request, cfg *serverConfig, reqID string, openaiReq openaiChatCompletionRequest) error {
	openaiReq.Stream = true

	var lastErr error
	var upResp *http.Response
	var keyIdx int = -1

	for attempt := 0; attempt < 5; attempt++ {
		apiKey := cfg.providerAPIKey
		keyIdx = -1

		if cfg.keys != nil {
			apiKey = cfg.keys.getNextKey()
			for i, k := range cfg.keys.keys {
				if k == apiKey {
					keyIdx = i
					break
				}
			}
		}

		bodyBytes, err := json.Marshal(openaiReq)
		if err != nil {
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			return err
		}

		upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cfg.upstreamURL, bytes.NewReader(bodyBytes))
		if err != nil {
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			return err
		}
		upReq.Header.Set("Content-Type", "application/json")
		upReq.Header.Set("Authorization", "Bearer "+apiKey)

		client := &http.Client{Timeout: 0} // streaming: no client timeout
		upRespTemp, err := client.Do(upReq)
		if err != nil {
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			lastErr = err
			continue
		}

		log.Printf("[%s] upstream status=%d (stream, attempt %d)", reqID, upRespTemp.StatusCode, attempt+1)

		// Check for 429 error
		if upRespTemp.StatusCode == 429 {
			upRespTemp.Body.Close()
			lastErr = fmt.Errorf("rate limited (429) on attempt %d, trying next key", attempt+1)
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			time.Sleep(time.Duration(100+attempt*100) * time.Millisecond)
			continue
		}

		// Error but not 429 - propagate as-is
		if upRespTemp.StatusCode < 200 || upRespTemp.StatusCode >= 300 {
			raw, _ := io.ReadAll(upRespTemp.Body)
			upRespTemp.Body.Close()
			if keyIdx >= 0 {
				cfg.keys.releaseKey(keyIdx)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(upRespTemp.StatusCode)
			_, _ = w.Write(raw)
			logForwardedUpstreamBody(reqID, cfg, raw)
			return fmt.Errorf("upstream status %d, body=%s", upRespTemp.StatusCode, string(raw))
		}

		// Success - set up for streaming
		upResp = upRespTemp
		break
	}

	if upResp == nil {
		return fmt.Errorf("upstream request failed after 5 attempts: %w", lastErr)
	}

	defer func() {
		upResp.Body.Close()
		if keyIdx >= 0 && cfg.keys.rotation == "least_used" {
			cfg.keys.releaseKey(keyIdx)
		}
	}()

	// Stream the response directly to client
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming_not_supported")
		return errors.New("http.Flusher not supported")
	}

	reader := bufio.NewReader(upResp.Body)
	chunkCount := 0
	textChars := 0
	var preview strings.Builder

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}

		// Pass the line directly
		if _, err := fmt.Fprint(w, line, "\n"); err != nil {
			return err
		}
		flusher.Flush()

		// Track chunks for logging
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "[DONE]" {
				break
			}
			var chunk openaiChatCompletionChunk
			if err := json.Unmarshal([]byte(data), &chunk); err == nil {
				chunkCount++
				if len(chunk.Choices) > 0 {
					if chunk.Choices[0].Delta.Content != nil {
						textChars += len([]rune(*chunk.Choices[0].Delta.Content))
						if cfg.logStreamPreviewMax > 0 && preview.Len() < cfg.logStreamPreviewMax {
							preview.WriteString(takeFirstRunes(*chunk.Choices[0].Delta.Content, cfg.logStreamPreviewMax-preview.Len()))
						}
					}
				}
			}
		}
	}

	if cfg.logStreamPreviewMax > 0 {
		log.Printf("[%s] stream summary chunks=%d text_chars=%d preview=%q", reqID, chunkCount, textChars, preview.String())
	} else {
		log.Printf("[%s] stream summary chunks=%d text_chars=%d", reqID, chunkCount, textChars)
	}
	return nil
}

func writeJSONError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "proxy_error",
			"code":    code,
			"message": code,
		},
	})
}

func logForwardedRequest(reqID string, cfg *serverConfig, openaiReq openaiChatCompletionRequest) {
	inSummary := map[string]any{
		"model":      openaiReq.Model,
		"max_tokens": openaiReq.MaxTokens,
		"stream":     openaiReq.Stream,
		"messages":   len(openaiReq.Messages),
	}
	log.Printf("[%s] inbound summary=%s", reqID, mustJSONTrunc(inSummary, cfg.logBodyMax))
	log.Printf("[%s] forward url=%s", reqID, cfg.upstreamURL)
	log.Printf("[%s] forward body=%s", reqID, mustJSONTrunc(openaiReq, cfg.logBodyMax))
}

func logForwardedUpstreamBody(reqID string, cfg *serverConfig, body []byte) {
	if cfg.logBodyMax == 0 {
		return
	}
	s := string(body)
	if len([]rune(s)) > cfg.logBodyMax {
		s = string([]rune(s)[:cfg.logBodyMax]) + "...(truncated)"
	}
	log.Printf("[%s] upstream body=%s", reqID, s)
}

func mustJSONTrunc(v any, maxChars int) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf(`{"_error":"json_marshal_failed","detail":%q}`, err.Error())
	}
	s := string(b)
	if maxChars == 0 {
		return "(disabled)"
	}
	if len([]rune(s)) > maxChars {
		return string([]rune(s)[:maxChars]) + "...(truncated)"
	}
	return s
}

func takeFirstRunes(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
