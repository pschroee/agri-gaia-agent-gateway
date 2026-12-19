// Package llmproxy forwards the sandboxes' model calls to the provider.
// The key stays with the orchestrator; only POST calls with a model from
// the catalog are let through.
package llmproxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"agw/internal/config"
)

const (
	maxConcurrent      = 32
	defaultBufferBytes = 512 << 20
)

// allowedPaths are the endpoints per API kind; everything else (files, batches,
// fine-tuning …) stays closed to the agent.
var allowedPaths = map[string][]string{
	"openai-completions": {"chat/completions"},
	"openai-responses":   {"responses"},
	"anthropic-messages": {"v1/messages", "messages"},
}

type Proxy struct {
	cat     *config.Catalog
	sem     chan struct{}
	buffers bodyPool
	rec     Recorder
	// retry: repetition of calls that failed before the first byte (experiment runs only), see retry.go.
	retry RetryConfig

	mu       sync.Mutex
	inFlight map[string]int // per chat
}

// SetRecorder turns on attribution and billing. Without a recorder (tests)
// nothing is recorded and the origin is not checked.
func (p *Proxy) SetRecorder(r Recorder) { p.rec = r }

// SetRetry sets the policy for repeating failed upstream calls of experiment runs (default: DefaultRetry).
func (p *Proxy) SetRetry(c RetryConfig) { p.retry = c }

func New(cat *config.Catalog) *Proxy {
	return &Proxy{buffers: bodyPool{limit: defaultBufferBytes}, cat: cat, sem: make(chan struct{}, maxConcurrent), retry: DefaultRetry(), inFlight: map[string]int{}}
}

// enter counts a running call of the chat; false if the limit is reached.
func (p *Proxy) enter(chatID string, max int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if max > 0 && p.inFlight[chatID] >= max {
		return false
	}
	p.inFlight[chatID]++
	return true
}

func (p *Proxy) leave(chatID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight[chatID]--; p.inFlight[chatID] <= 0 {
		delete(p.inFlight, chatID)
	}
}

// modelOf reads the model strictly: exactly one key that, ignoring case,
// is called "model", spelled exactly like that and a
// string. encoding/json otherwise matches keys leniently (last match
// wins), the provider exactly – that would allow bypassing the list.
func modelOf(body []byte) (string, error) {
	model, found := "", 0
	err := walkFields(body, func(key string, val []byte) error {
		if !strings.EqualFold(key, "model") {
			return nil
		}
		found++
		if key != "model" || len(val) == 0 || val[0] != '"' || json.Unmarshal(val, &model) != nil {
			return errors.New("field model ambiguous or not a string")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found != 1 {
		return "", errors.New("field model missing or present more than once")
	}
	return model, nil
}

// toolsetOf extracts the tools of a request body and returns their canonical form (keys sorted by encoding/json,
// which sorts map keys) with its SHA-256 (X5.6). ok is false when the request carries no tools list.
func toolsetOf(body []byte) (sha string, tools json.RawMessage, ok bool) {
	var raw []byte
	if walkFields(body, func(key string, val []byte) error {
		if key == "tools" {
			raw = val
		}
		return nil
	}) != nil || raw == nil {
		return "", nil, false
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "", nil, false
	}
	canon, err := json.Marshal(v)
	if err != nil {
		return "", nil, false
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), canon, true
}

// maxInstanceHeader bounds the value of a recorded response header.
const maxInstanceHeader = 256

// instanceHeaders picks the named response headers (the ones that identify the serving instance behind a
// model farm). Names are recorded lower case; an absent header is left out, a long value cut.
func instanceHeaders(h http.Header, names []string) map[string]string {
	var out map[string]string
	for _, n := range names {
		v := strings.ToValidUTF8(h.Get(n), "")
		if v == "" {
			continue
		}
		if r := []rune(v); len(r) > maxInstanceHeader {
			v = string(r[:maxInstanceHeader])
		}
		if out == nil {
			out = map[string]string{}
		}
		out[strings.ToLower(n)] = v
	}
	return out
}

// compactionSystemPrompt starts the system prompt of pi's summarisation request (pi-coding-agent
// compaction/utils.js, SUMMARIZATION_SYSTEM_PROMPT). The request carries no tools and one user message with the
// conversation; the proxy marks it in request_meta (purpose "compaction", #281) so that the evaluation sees the
// summaries apart from the agent's own turns.
const compactionSystemPrompt = "You are a context summarization assistant."

// PurposeCompaction is the value of request_meta["purpose"] for a summarisation request of pi.
const PurposeCompaction = "compaction"

// isCompactionRequest reports whether the first message is pi's summarisation system prompt. Only that first
// message is looked at, and only its start; the text is never recorded.
func isCompactionRequest(first json.RawMessage) bool {
	var m struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(first, &m) != nil || (m.Role != "system" && m.Role != "developer") {
		return false
	}
	var text string
	if json.Unmarshal(m.Content, &text) != nil {
		var parts []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(m.Content, &parts) != nil || len(parts) == 0 {
			return false
		}
		text = parts[0].Text
	}
	return strings.HasPrefix(strings.TrimSpace(text), compactionSystemPrompt)
}

// requestMetaOf describes the shape of the request as it is sent (after the proxy's own fields are set):
// whether thinking was asked for, the output limit, the tags and whether it is a compaction request. Only
// these; never the messages.
func requestMetaOf(body []byte) map[string]any {
	var req struct {
		MaxTokens           *int64          `json:"max_tokens"`
		MaxCompletionTokens *int64          `json:"max_completion_tokens"`
		Tags                json.RawMessage `json:"tags"`
		ReasoningEffort     json.RawMessage `json:"reasoning_effort"`
		ChatTemplateKwargs  *struct {
			EnableThinking *bool `json:"enable_thinking"`
		} `json:"chat_template_kwargs"`
		Thinking *struct {
			Type string `json:"type"`
		} `json:"thinking"`
		Messages compactionFlag `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	meta := map[string]any{}
	switch {
	case req.MaxTokens != nil:
		meta["max_tokens"] = *req.MaxTokens
	case req.MaxCompletionTokens != nil:
		meta["max_tokens"] = *req.MaxCompletionTokens
	}
	switch {
	case req.ChatTemplateKwargs != nil && req.ChatTemplateKwargs.EnableThinking != nil:
		meta["thinking"] = onOff(*req.ChatTemplateKwargs.EnableThinking)
	case req.Thinking != nil && req.Thinking.Type == "enabled":
		meta["thinking"] = "on"
	case req.Thinking != nil && req.Thinking.Type == "disabled":
		meta["thinking"] = "off"
	}
	// Record the requested effort, not a claim about the provider's internal behavior.
	// Never put arbitrary sandbox-controlled strings in the metadata.
	var effort string
	if json.Unmarshal(req.ReasoningEffort, &effort) == nil {
		switch effort {
		case "none", "off", "minimal", "low", "medium", "high", "xhigh", "max":
			meta["reasoning_effort"] = effort
		}
	}
	var tags []string
	if json.Unmarshal(req.Tags, &tags) == nil && len(tags) > 0 {
		meta["tags"] = tags
	}
	if req.Messages {
		meta["purpose"] = PurposeCompaction
	}
	return meta
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func deny(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "agw-proxy: " + msg}})
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/llm/")
	if !ok {
		deny(w, http.StatusNotFound, "unknown path")
		return
	}
	provID, subPath, _ := strings.Cut(rest, "/")
	prov, ok := p.cat.Provider(provID)
	if !ok {
		deny(w, http.StatusNotFound, "unknown provider "+provID)
		return
	}
	if r.Method != http.MethodPost {
		deny(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var chatID, slotID, srcIP string
	var att Attribution
	if p.rec != nil {
		srcIP, _, _ = net.SplitHostPort(r.RemoteAddr)
		att = p.rec.Attribute(srcIP)
		chatID, slotID = att.ChatID, att.SlotID
		if chatID == "" {
			slog.Warn("LLM proxy: call without an assigned slot refused", "from", srcIP)
			deny(w, http.StatusForbidden, "call cannot be attributed to a chat")
			return
		}
	}
	pathOK := false
	for _, a := range allowedPaths[prov.API] {
		if subPath == a {
			pathOK = true
		}
	}
	if !pathOK {
		slog.Warn("LLM proxy: path refused", "provider", provID, "path", subPath)
		deny(w, http.StatusForbidden, "path not allowed: "+subPath)
		return
	}
	if p.rec != nil {
		if !p.enter(chatID, att.MaxConcurrent) {
			slog.Warn("LLM proxy: limit of concurrent agents reached", "chat", chatID, "limit", att.MaxConcurrent)
			p.rec.LimitHit(chatID, att.MaxConcurrent)
			deny(w, http.StatusTooManyRequests, "limit of concurrent agents of this chat reached (at most "+strconv.Itoa(att.MaxConcurrent)+")")
			return
		}
		defer p.leave(chatID)
		// The model-cost budget of an autonomous plan (A-E1, D1.9) or the limits of an experiment run (X3) are
		// checked before the call is forwarded.
		if att.Budget != nil {
			if err := att.Budget(chatID); err != nil {
				slog.Warn("LLM proxy: budget refused the call", "chat", chatID, "reason", err)
				deny(w, http.StatusTooManyRequests, err.Error())
				return
			}
		}
	}
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	default:
		deny(w, http.StatusTooManyRequests, "too many concurrent requests")
		return
	}
	body, release, err := p.buffers.read(r)
	defer release()
	if err != nil {
		switch err {
		case errTooLarge:
			deny(w, http.StatusRequestEntityTooLarge, err.Error())
		case errBusy:
			deny(w, http.StatusTooManyRequests, err.Error())
		default:
			deny(w, http.StatusBadRequest, "cannot read request body")
		}
		return
	}
	model, err := modelOf(body)
	if err != nil {
		slog.Warn("LLM proxy: request refused", "provider", provID, "reason", err)
		deny(w, http.StatusBadRequest, err.Error())
		return
	}
	// X3.1: an experiment run accepts only the chat's model, not just any model of the catalog (the title
	// model included, which is why titles are off for experiment chats).
	modelID := provID + "/" + model
	_, mcfg, known := p.cat.Lookup(modelID)
	if att.Model != "" && modelID != att.Model {
		slog.Warn("LLM proxy: model refused in experiment run", "chat", chatID, "model", model)
		deny(w, http.StatusForbidden, "model not allowed in this experiment run: "+model)
		return
	}
	if !known {
		slog.Warn("LLM proxy: model refused", "provider", provID, "model", model)
		deny(w, http.StatusForbidden, "model not allowed: "+model)
		return
	}
	// X3.6: for an experiment run the proxy sets temperature and seed, but only where the catalog says the
	// model takes them; the values actually sent are recorded with the call.
	var sentTemp *float64
	var sentSeed *int64
	if att.Experiment {
		if mcfg.TakesTemperature() {
			t := att.Temperature
			sentTemp = &t
		}
		if mcfg.TakesSeed() && att.Seed != 0 {
			s := att.Seed
			sentSeed = &s
		}
	}
	// The proxy owns these fields of the request, whatever the sandbox sent: the tags of the model (a tag group
	// of a model farm, placing every call) and, for an experiment run, temperature and seed (X3.6). The sandbox
	// cannot get around the tags by calling the proxy itself, because the proxy overwrites them here, and a
	// duplicated key is refused (setFields).
	owned := map[string]json.RawMessage{}
	if len(mcfg.RequestTags) > 0 {
		owned["tags"], _ = json.Marshal(mcfg.RequestTags)
	}
	if sentTemp != nil {
		owned["temperature"] = json.RawMessage(strconv.FormatFloat(*sentTemp, 'g', -1, 64))
	}
	if sentSeed != nil {
		owned["seed"] = json.RawMessage(strconv.FormatInt(*sentSeed, 10))
	}
	if len(owned) > 0 {
		rewritten, err := setFields(body, owned)
		if err != nil {
			slog.Warn("LLM proxy: request refused", "provider", provID, "reason", err)
			deny(w, http.StatusBadRequest, err.Error())
			return
		}
		body = rewritten
	}
	requestMeta := requestMetaOf(body)
	// X5.6: the tool list of the request as sent (the sampling fields do not touch it).
	toolsSHA, toolsJSON, hasTools := toolsetOf(body)
	target, err := url.Parse(prov.Upstream)
	if err != nil {
		deny(w, http.StatusBadGateway, "upstream address invalid")
		return
	}
	started := time.Now()
	transport := p.cat.ModelTransport
	if transport == nil {
		transport = http.DefaultTransport
	}
	var rt *retryTransport
	if att.Experiment {
		rt = &retryTransport{base: transport, body: func() io.ReadCloser { return io.NopCloser(bytes.NewReader(body)) },
			log: provID, cfg: p.retry, chat: chatID}
		transport = rt
	}
	rp := &httputil.ReverseProxy{
		Transport: transport,
		ModifyResponse: func(resp *http.Response) error {
			if p.rec == nil {
				return nil
			}
			// Issue #151: the proxy reads every response to meter tokens. A compressed body would pass
			// through it unreadable and the call would be recorded with zeros while pi decodes it. The
			// outgoing request asks for no encoding, so the transport usually decompresses already; this
			// covers an upstream that compresses anyway.
			if err := decompress(resp); err != nil {
				slog.Error("LLM proxy: compressed response not readable", "provider", provID, "error", err)
				return err
			}
			m := newMeter(prov.API)
			status := resp.StatusCode
			requestMeta := metaWithRetries(requestMeta, rt)
			resp.Body = &meteredBody{ReadCloser: resp.Body, m: m, done: func(c Call) {
				c.ChatID, c.SlotID, c.SourceIP, c.Status = chatID, slotID, srcIP, status
				c.Model = provID + "/" + model
				c.Temperature, c.Seed = sentTemp, sentSeed
				c.RequestMeta = requestMeta
				c.UpstreamHeaders = instanceHeaders(resp.Header, mcfg.InstanceHeaders)
				c.StartedAt, c.Duration = started, time.Since(started)
				c.DurationMs = c.Duration.Milliseconds()
				c.RequestBytes = int64(len(body))
				if hasTools {
					c.ToolsSHA256, c.Tools = toolsSHA, toolsJSON
				}
				if cost, peak, ok := p.cat.Cost(c.Model, c.Usage, started); ok {
					c.Cost, c.Peak = cost, peak
				}
				if lc, ok := p.cat.ListCost(c.Model, c.Usage); ok {
					c.ListCost = lc
				}
				p.rec.Record(c)
			}}
			return nil
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = target.Scheme
			pr.Out.URL.Host = target.Host
			pr.Out.URL.Path = strings.TrimRight(target.Path, "/") + "/" + subPath
			pr.Out.URL.RawPath = ""
			pr.Out.Host = target.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Api-Key")
			// Issue #151: no Accept-Encoding from the sandbox. The Go transport then negotiates gzip itself
			// and decompresses the answer transparently, so the meter sees the plain SSE/JSON. Forwarding
			// the sandbox's header would leave the body compressed here.
			pr.Out.Header.Del("Accept-Encoding")
			if key := prov.APIKey(); key != "" {
				if prov.API == "anthropic-messages" {
					pr.Out.Header.Set("X-Api-Key", key)
				} else {
					pr.Out.Header.Set("Authorization", "Bearer "+key)
				}
			}
			pr.Out.Body = io.NopCloser(bytes.NewReader(body))
			pr.Out.ContentLength = int64(len(body))
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			slog.Error("LLM proxy: upstream error", "provider", provID, "error", err)
			if p.rec != nil && rt != nil && len(rt.Retries) > 0 {
				// Every attempt failed without an answer: keep the attempts with a call of status 502, so the
				// run's record shows what the proxy did.
				c := Call{ChatID: chatID, SlotID: slotID, SourceIP: srcIP, Status: http.StatusBadGateway, Model: provID + "/" + model,
					Temperature: sentTemp, Seed: sentSeed, RequestMeta: metaWithRetries(requestMeta, rt), StartedAt: started,
					Duration: time.Since(started), RequestBytes: int64(len(body))}
				c.DurationMs = c.Duration.Milliseconds()
				p.rec.Record(c)
			}
			deny(w, http.StatusBadGateway, "upstream not reachable")
		},
	}
	rp.ServeHTTP(w, r)
}
