package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/requestmemory"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/streaming"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/upstreamdump"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

// Client performs signed AI Studio RPCs.
type Client struct {
	Session       *Session
	Transport     *transport.Manager
	Signer        *waa.Signer
	Settings      *config.Settings
	ModelTurns    *ModelTurnHistory
	captureBudget *requestmemory.Budget
	bgCtx         context.Context
	bgCancel      context.CancelFunc
	followupSem   chan struct{}
}

// GenerationOptions carries model-turn scoping for a generation attempt.
type GenerationOptions struct {
	// Account binds signing and transport to the attempt's selected credentials.
	Account *SessionContext
	// Scope keys the model-turn replay cache ("" disables restoration).
	Scope string
	// Migration tracks eligible unobserved turns across 400 retries.
	Migration *HistorySignatureMigration
	// Trace records the signature lifecycle for this request.
	Trace *signatures.Trace
	// RequestID attaches the gateway request id for exchange snapshots.
	RequestID string
	Attempt   int
}

// Prepared is a signed request ready for replay.
type Prepared struct {
	URL       string
	Body      []byte
	Headers   map[string]string
	Cookies   map[string]string
	AuthUser  string
	AuthFile  string
	Tier      string
	Proxy     string
	ModelTurn *ModelTurnContext

	trace      *signatures.Trace
	requestID  string
	attempt    int
	pagePrompt string
	model      string
}

// Event is one streaming event from the upstream.
type Event struct {
	Type         string
	Status       int
	Text         string
	Parts        []domain.ResponsePart
	Usage        map[string]any
	FinishReason int
	FinishSet    bool
	ResponseID   string
	Err          error
}

// NewClient creates a gateway client.
func NewClient(session *Session, manager *transport.Manager, signer *waa.Signer, settings *config.Settings) *Client {
	budget := 64 << 20
	if settings != nil && settings.InflightMemoryBytes > 0 {
		budget = max(1, min(settings.InflightMemoryBytes/2, 256<<20))
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Client{
		Session: session, Transport: manager, Signer: signer, Settings: settings,
		ModelTurns: NewModelTurnHistory(), captureBudget: requestmemory.NewBudget(budget),
		bgCtx: bgCtx, bgCancel: bgCancel, followupSem: make(chan struct{}, 8),
	}
}

// Close cancels background browser follow-up tasks owned by this client.
func (c *Client) Close() {
	if c != nil && c.bgCancel != nil {
		c.bgCancel()
	}
	if c != nil && c.Session != nil {
		c.Session.Close()
	}
}

func (c *Client) maxStreamChunkBytes() int {
	if c != nil && c.Settings != nil && c.Settings.MaxStreamChunkBytes > 0 {
		return c.Settings.MaxStreamChunkBytes
	}
	return 32 << 20
}

// ComputeTurnScope derives the model-turn cache scope from the request shape
// and serving credentials.
func ComputeTurnScope(keyID, authFile, authUser, model string, systemInstruction any, tools, toolConfig any) string {
	cleanModel := strings.TrimPrefix(model, "models/")
	if systemInstruction == nil {
		systemInstruction = ""
	}
	if tools == nil {
		tools = []any{}
	}
	if toolConfig == nil {
		toolConfig = []any{}
	}
	return signatures.Hash([]any{keyID, authFile, authUser, cleanModel, systemInstruction, tools, toolConfig})
}

func (c *Client) upstreamReadTimeout() time.Duration {
	if c != nil && c.Settings != nil && c.Settings.UpstreamReadTimeout > 0 {
		return time.Duration(c.Settings.UpstreamReadTimeout * float64(time.Second))
	}
	return 0
}

// Prepare signs a request and returns the prepared body/headers.
func (c *Client) Prepare(ctx context.Context, req *wire.Request, opts *GenerationOptions) (*Prepared, error) {
	if opts == nil {
		opts = &GenerationOptions{}
	}
	// Clone the top-level Request so ModelTurns.Prepare / SessionToken / Snapshot
	// never mutate the caller's request across retry attempts or account switches.
	reqCopy := *req
	if req.Contents != nil {
		reqCopy.Contents = append([]*wire.Content(nil), req.Contents...)
	}
	reqCopy.SessionToken = nil
	reqCopy.Snapshot = nil

	var modelTurn *ModelTurnContext
	if opts.Scope != "" && c.ModelTurns != nil {
		var token string
		reqCopy.Contents, token, modelTurn = c.ModelTurns.Prepare(opts.Scope, reqCopy.Contents, opts.Migration, opts.Trace)
		if token != "" {
			reqCopy.SessionToken = &token
		}
		if opts.Trace != nil {
			opts.Trace.RecordUpstreamOut(reqCopy.Contents, token != "")
			opts.Trace.EmitOutboundLog()
		}
	} else if opts.Trace != nil {
		opts.Trace.RecordUpstreamOut(reqCopy.Contents, false)
		opts.Trace.EmitOutboundLog()
	}
	var sess SessionContext
	if opts.Account != nil {
		sess = *opts.Account
	} else {
		sess = c.Session.Context()
	}
	prompt := pagePrompt(reqCopy.Contents)
	_, digest := waa.ComputeContentDigest(reqCopy.Contents)
	proxy, err := c.Session.ResolveProxyFor(sess)
	if err != nil {
		// Fail closed: the bridge subprocess could not be started; the error
		// carries actionable guidance and must not degrade to a direct
		// connection (real-IP leak) or an opaque client error.
		return nil, domain.TransportErrorf("%s", err.Error())
	}
	if c.Signer == nil {
		return nil, domain.TransportErrorf("WAA signer is not configured")
	}
	requestctx.RecordEvent(ctx, "signing", "正在生成请求签名")
	mint, err := c.Signer.MintProofWithPrompt(ctx, sess.Cookies, sess.AuthUser, sess.Tier, reqCopy.Model, digest, prompt, nil, proxy)
	if err != nil {
		if errors.Is(err, waa.ErrEmptyCookies) {
			return nil, domain.SessionExpiredf("%s", err.Error())
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, domain.TransportErrorf("%s", err.Error())
	}
	signedMsg := "请求签名完成"
	if mint.PoolState != "" {
		suffix := ""
		if mint.Recreated {
			suffix = " · 重建"
		}
		signedMsg = fmt.Sprintf("请求签名完成 · %s%s (acquire=%dms, mint=%dms)", mint.PoolState, suffix, mint.AcquireMs, mint.MintMs)
	}
	requestctx.RecordEvent(ctx, "signed", signedMsg)
	proof := mint.Proof
	reqCopy.Snapshot = &proof
	headers := map[string]string{}
	activeWAA := config.ActiveWAAServer()
	if ua := strings.TrimSpace(activeWAA.UserAgent); ua != "" {
		headers["User-Agent"] = ua
	}
	for k, v := range activeWAA.Headers {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "host" || lk == "cookie" || strings.TrimSpace(v) == "" {
			continue
		}
		headers[k] = v
	}
	for k, v := range mint.Headers {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "host" || lk == "cookie" {
			continue
		}
		headers[k] = v
	}
	if authUser := strings.TrimSpace(sess.AuthUser); authUser != "" {
		headers["X-Goog-AuthUser"] = authUser
	}
	headers["X-AIStudio-Visit-Id"] = VisitIDFor(sess)
	body := wire.Encode(&reqCopy)
	return &Prepared{
		URL: transport.GenerateContentURL, Body: []byte(body), Headers: headers,
		Cookies: sess.Cookies, AuthUser: sess.AuthUser, AuthFile: sess.AuthFile,
		Tier: sess.Tier, Proxy: proxy,
		ModelTurn: modelTurn, trace: opts.Trace, requestID: opts.RequestID, attempt: opts.Attempt,
		pagePrompt: prompt, model: reqCopy.Model,
	}, nil
}

// ExecutePrepared replays a prepared request and parses the buffered response.
func (c *Client) ExecutePrepared(ctx context.Context, prepared *Prepared) (*domain.ModelOutput, error) {
	start := time.Now()
	requestctx.BeginUpstream(ctx)
	timeout := c.upstreamReadTimeout()
	resp, err := c.Transport.Do(ctx, transport.RequestOptions{
		URL: prepared.URL, Body: prepared.Body, Headers: prepared.Headers,
		Cookies: prepared.Cookies, AuthUser: prepared.AuthUser, Tier: prepared.Tier,
		Proxy: prepared.Proxy, MaxBytes: int64(c.maxStreamChunkBytes()),
		Timeout:          timeout,
		OnResponseStatus: func(status int) { recordUpstreamStatus(ctx, status) },
	})
	if err != nil {
		return nil, upstreamResponseError(ctx, err, timeout)
	}
	c.observeSetCookies(prepared.AuthFile, prepared.Cookies, resp.Header)
	elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
	output, parseErr := c.parseBufferedResponse(resp)
	if parseErr == nil && len(output.Candidates) > 0 {
		recordCandidateProgress(ctx, &output.Candidates[0])
	}
	exchange := c.newResponseCapture()
	exchange.add(resp.Body)
	exchange.complete = resp.BodyComplete
	if exchange.extended && !exchange.complete && exchange.reason == "" {
		exchange.reason = "response_sample_only"
	}
	c.saveExchange(prepared, resp.Status, resp.Header, exchange, resp.SentHeaders, resp.HTTPVersion, elapsedMs, parseErr != nil || len(output.Candidates) == 0)
	if parseErr == nil {
		c.finalizeUnaryOutput(prepared, output)
		c.scheduleBrowserCountTokensFollowup(prepared)
	}
	return output, parseErr
}

func recordUpstreamStatus(ctx context.Context, status int) {
	if tracker := requestctx.GetTracker(ctx); tracker != nil {
		tracker.MarkUpstreamStatus(status)
		requestctx.RecordEvent(ctx, "upstream", fmt.Sprintf("收到上游响应头 · HTTP %d", status))
	}
}

func recordCandidateProgress(ctx context.Context, candidate *domain.Candidate) {
	requestctx.RecordOutput(ctx, candidate.Thinking != "" || len(candidate.ReasoningImages) > 0, candidate.HasContent())
}

func upstreamResponseError(ctx context.Context, err error, timeout time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch {
	case errors.Is(err, transport.ErrResponseTooLarge):
		return domain.SizeLimitError()
	case errors.Is(err, requestmemory.ErrLimitExceeded):
		return domain.MemoryLimitError()
	case errors.Is(err, context.DeadlineExceeded):
		if timeout > 0 {
			return domain.TransportErrorf("upstream response timed out after %v", timeout)
		}
		return domain.TransportErrorf("upstream request timed out")
	default:
		return domain.TransportErrorf("%s", err)
	}
}

const maxFollowupPromptBytes = 32 << 10

// pagePrompt extracts the current user turn text for the page-behavior
// CountTokens follow-up, scanning all parts (including after media parts).
func pagePrompt(contents []*wire.Content) string {
	for i := len(contents) - 1; i >= 0; i-- {
		content := contents[i]
		if content == nil || content.Role != "user" || len(content.Parts) == 0 {
			continue
		}
		var sb strings.Builder
		for _, part := range content.Parts {
			if part == nil || part.Text == nil || *part.Text == "" {
				continue
			}
			rem := maxFollowupPromptBytes - sb.Len()
			if rem <= 0 {
				break
			}
			t := *part.Text
			if len(t) > rem {
				t = t[:rem]
			}
			sb.WriteString(t)
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	return ""
}

// scheduleBrowserCountTokensFollowup mimics the real AI Studio page: about
// 2.2s after a successful GenerateContent it re-counts the current user turn.
// Always uses credentials frozen in prepared (never re-reads live session).
func (c *Client) scheduleBrowserCountTokensFollowup(prepared *Prepared) {
	if c == nil || c.Transport == nil || prepared == nil || !browserCountTokensFollowupEnabled() || !strings.HasSuffix(strings.TrimRight(prepared.URL, "/"), "/GenerateContent") {
		return
	}
	prompt := prepared.pagePrompt
	if prompt == "" {
		return
	}
	model := strings.TrimPrefix(prepared.model, "models/")
	if model == "" {
		return
	}
	parentCtx := c.bgCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return
	}
	sem := c.followupSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			return
		}
	}
	cookies := make(map[string]string, len(prepared.Cookies))
	for k, v := range prepared.Cookies {
		cookies[k] = v
	}
	authUser := prepared.AuthUser
	authFile := prepared.AuthFile
	tier := prepared.Tier
	proxy := prepared.Proxy
	visitID := VisitIDFor(SessionContext{AuthFile: authFile})
	go func() {
		if sem != nil {
			defer func() { <-sem }()
		}
		timer := time.NewTimer(2200 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-parentCtx.Done():
			return
		}
		ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
		defer cancel()
		body, _ := json.Marshal([]any{"models/" + model, []any{[]any{[]any{nil, prompt}, "user"}}})
		resp, err := c.Transport.Do(ctx, transport.RequestOptions{
			URL: transport.CountTokensURL, Body: body, Cookies: cookies,
			AuthUser: authUser, Tier: tier, Proxy: proxy,
			Headers: map[string]string{
				"Content-Type":        "application/json+protobuf",
				"X-AIStudio-Visit-Id": visitID,
			},
			MaxBytes: 64 << 10,
			Timeout:  25 * time.Second,
		})
		if err == nil && resp != nil {
			c.observeSetCookies(authFile, cookies, resp.Header)
		} else if err != nil {
			logging.Debug("browser-followup", "页面行为 CountTokens 补发失败（不影响主请求）: %v", err)
		}
	}()
}

func (c *Client) observeSetCookies(authFile string, before map[string]string, hdr http.Header) {
	if c != nil && c.Session != nil {
		c.Session.ObserveSetCookies(authFile, before, hdr)
	}
}

func browserCountTokensFollowupEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AISTUDIO_BROWSER_COUNTTOKENS_FOLLOWUP"))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// GenerateContent signs, sends and parses a generation request.
func (c *Client) GenerateContent(ctx context.Context, req *wire.Request, opts *GenerationOptions) (*domain.ModelOutput, error) {
	prepared, err := c.Prepare(ctx, req, opts)
	if err != nil {
		return nil, err
	}
	return c.ExecutePrepared(ctx, prepared)
}

func (c *Client) finalizeUnaryOutput(prepared *Prepared, output *domain.ModelOutput) {
	if prepared == nil || output == nil || len(output.Candidates) == 0 {
		return
	}
	candidate := &output.Candidates[0]
	if prepared.trace != nil && len(candidate.OrderedParts) > 0 {
		prepared.trace.RecordUpstreamInParts(candidate.OrderedParts)
	}
	if prepared.ModelTurn != nil && !candidate.ToolInterrupted {
		capture := prepared.ModelTurn.Capture()
		capture.Add(candidate.RawParts, output.ResponseID)
		capture.Finish(candidate.FinishReason)
	}
}

func classifyHTTP200Sample(body, contentType string) error {
	if domain.IsLoginRedirectPayload(body) {
		return domain.SessionExpiredf("登录态已失效: 被重定向至 Google 登录页")
	}
	if domain.IsHTMLPayload(body, contentType) {
		return domain.TransportErrorf("upstream returned HTML error page on HTTP 200")
	}
	if e := domain.ClassifyStandaloneError(body); e != nil {
		return e
	}
	return nil
}

func (c *Client) parseBufferedResponse(resp *transport.Response) (*domain.ModelOutput, error) {
	body := string(resp.Body)
	if resp.Status != 200 {
		return nil, classifyStatus(resp.Status, body, resp.Header)
	}
	if err := classifyHTTP200Sample(body, resp.Header.Get("Content-Type")); err != nil {
		return nil, err
	}
	output, err := wire.ParseTextOutput(body)
	if err != nil {
		// The gateway has historically prioritized surrogate errors when a
		// buffered payload also contains invalid UTF-8.
		if errors.Is(err, wire.ErrInvalidJSONUTF8) {
			if surrogateErr := wire.ValidateJSONSurrogates(body, false); surrogateErr != nil {
				err = surrogateErr
			}
		}
		return nil, domain.TransportErrorf("%s", err.Error())
	}
	return output, nil
}

func classifyStatus(status int, body string, headers http.Header) error {
	if domain.IsLoginRedirectPayload(body) {
		return domain.SessionExpiredf("登录态已失效: 被重定向至 Google 登录页")
	}
	if status >= 300 && status < 400 {
		target, err := url.Parse(headers.Get("Location"))
		if err == nil && target.Scheme == "https" {
			switch strings.ToLower(target.Hostname()) {
			case "accounts.google.com":
				return domain.SessionExpiredf("登录态已失效: 被重定向至 Google 登录页")
			case "aistudio.google.com":
				if target.Path == "/welcome" || strings.HasPrefix(target.Path, "/welcome/") {
					return domain.SessionExpiredf("登录态已失效: 被重定向至 Google 登录页")
				}
			}
		}
		return domain.TransportErrorf("upstream RPC returned an unexpected redirect (HTTP %d)", status)
	}
	return domain.ClassifyGenerationErrorWithContentType(status, body, headers.Get("Content-Type"))
}

// StreamGenerateContent signs and streams a generation request.
func (c *Client) StreamGenerateContent(ctx context.Context, req *wire.Request, opts *GenerationOptions) (<-chan Event, error) {
	prepared, err := c.Prepare(ctx, req, opts)
	if err != nil {
		return nil, err
	}
	return c.ExecutePreparedStream(ctx, prepared)
}

// ExecutePreparedStream replays a prepared request as a stream.
func (c *Client) ExecutePreparedStream(ctx context.Context, prepared *Prepared) (<-chan Event, error) {
	start := time.Now()
	requestCtx, cancel := context.WithCancel(ctx)
	readTimeout := c.upstreamReadTimeout()
	var headerTimer *time.Timer
	if readTimeout > 0 {
		headerTimer = time.AfterFunc(readTimeout, cancel)
	}
	requestctx.BeginUpstream(ctx)
	resp, err := c.Transport.DoStream(requestCtx, transport.RequestOptions{
		URL: prepared.URL, Body: prepared.Body, Headers: prepared.Headers,
		Cookies: prepared.Cookies, AuthUser: prepared.AuthUser, Tier: prepared.Tier,
		Proxy: prepared.Proxy,
	})
	if headerTimer != nil && !headerTimer.Stop() {
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, domain.TransportErrorf("upstream stream headers timed out after %v", readTimeout)
	}
	if err != nil {
		cancel()
		return nil, upstreamResponseError(ctx, err, 0)
	}
	recordUpstreamStatus(ctx, resp.StatusCode)
	c.observeSetCookies(prepared.AuthFile, prepared.Cookies, resp.Header)
	ch := make(chan Event, 1)
	go func() {
		defer cancel()
		c.pumpStream(requestCtx, resp, start, ch, prepared.ModelTurn, streamTrace(prepared), prepared, func() { c.scheduleBrowserCountTokensFollowup(prepared) })
	}()
	return ch, nil
}

// streamTrace extracts the trace captured on the prepared request.
func streamTrace(prepared *Prepared) *signatures.Trace {
	if prepared == nil {
		return nil
	}
	return prepared.trace
}

func requestHeadersSnapshot(resp *http.Response) [][2]string {
	if resp == nil || resp.Request == nil {
		return nil
	}
	keys := make([]string, 0, len(resp.Request.Header))
	for k := range resp.Request.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([][2]string, 0, len(keys))
	for _, k := range keys {
		for _, v := range resp.Request.Header[k] {
			out = append(out, [2]string{k, v})
		}
	}
	return out
}

func (c *Client) pumpStream(ctx context.Context, resp *http.Response, start time.Time, ch chan<- Event, modelTurn *ModelTurnContext, trace *signatures.Trace, prepared *Prepared, onFirstData func()) {
	defer close(ch)
	defer resp.Body.Close()

	send := func(ev Event) bool {
		select {
		case ch <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	firstDataFired := false
	fireFirstData := func() {
		if !firstDataFired && onFirstData != nil {
			firstDataFired = true
			onFirstData()
		}
	}

	exchange := c.newResponseCapture()
	failed := true
	defer func() {
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		if exchange.extended && !exchange.complete && exchange.reason == "" {
			exchange.reason = "response_ended_early"
		}
		c.saveExchange(prepared, resp.StatusCode, resp.Header, exchange, requestHeadersSnapshot(resp), resp.Proto, elapsedMs, failed)
	}()
	capture := (*ModelTurnCapture)(nil)
	if modelTurn != nil {
		capture = modelTurn.Capture()
	}
	if !send(Event{Type: "status", Status: resp.StatusCode}) {
		return
	}
	readTimeout := c.upstreamReadTimeout()
	var readTimer *time.Timer
	defer func() {
		if readTimer != nil {
			readTimer.Stop()
		}
	}()
	startRead := func() {
		if readTimeout <= 0 {
			return
		}
		if readTimer == nil {
			readTimer = time.AfterFunc(readTimeout, func() { _ = resp.Body.Close() })
		} else {
			readTimer.Reset(readTimeout)
		}
	}
	readExpired := func() bool { return readTimer != nil && !readTimer.Stop() }
	if resp.StatusCode != 200 {
		startRead()
		sample, err := io.ReadAll(io.LimitReader(resp.Body, upstreamdump.SampleBytes+1))
		exchange.add(sample)
		exchange.complete = !readExpired() && err == nil && len(sample) <= upstreamdump.SampleBytes
		send(Event{Type: "error", Err: classifyStatus(resp.StatusCode, string(exchange.sample()), resp.Header)})
		return
	}
	contentType := resp.Header.Get("Content-Type")
	parser := streaming.New(c.maxStreamChunkBytes())
	memory := requestmemory.FromContext(ctx)
	var previousUsage map[string]any
	sawContent := false
	sawFinish := false
	latestResponseID := ""
	latestFinishReason := 0
	toolInterrupted := false
	buffer := make([]byte, 64*1024)

	processChunk := func(raw any) bool {
		row, ok := raw.([]any)
		if !ok {
			return true
		}
		if usage := wire.ParseChunkUsage(row, previousUsage); len(usage) > 0 {
			previousUsage = usage
			if !send(Event{Type: "usage", Usage: usage}) {
				return false
			}
		}
		if rid := wire.ResponseChunkID(row); rid != "" {
			latestResponseID = rid
			if !send(Event{Type: "response_id", ResponseID: rid}) {
				return false
			}
		}
		candidate := wire.ParseResponseChunk(row)
		recordCandidateProgress(ctx, candidate)
		if trace != nil && len(candidate.OrderedParts) > 0 {
			trace.RecordUpstreamInParts(candidate.OrderedParts)
		}
		if capture != nil {
			capture.Add(candidate.RawParts, latestResponseID)
		}
		if candidate.HasContent() || candidate.Thinking != "" || len(candidate.ReasoningImages) > 0 {
			sawContent = true
			fireFirstData()
			if sawFinish {
				sawFinish = false
				latestFinishReason = 0
				toolInterrupted = false
				if !send(Event{Type: "finish_reason"}) {
					return false
				}
			}
		}
		if len(candidate.OrderedParts) > 0 {
			if !send(Event{Type: "ordered_parts", Parts: candidate.OrderedParts}) {
				return false
			}
		}
		if candidate.FinishReasonSet && candidate.FinishReason != 0 && candidate.FinishReason != wire.FinishContinuing {
			sawFinish = true
			latestFinishReason = candidate.FinishReason
			if !send(Event{Type: "finish_reason", FinishReason: candidate.FinishReason, FinishSet: true}) {
				return false
			}
			if candidate.FinishReason != wire.FinishStop {
				toolInterrupted = true
				if !send(Event{Type: "tool_interruption"}) {
					return false
				}
			}
		}
		return true
	}

	for {
		startRead()
		n, err := resp.Body.Read(buffer)
		expired := readExpired()
		if n > 0 {
			exchange.add(buffer[:n])
			if err := memory.ReserveResponse(parser.BufferedBytes() + n); err != nil {
				send(Event{Type: "error", Err: domain.MemoryLimitError()})
				return
			}
			chunks, perr := parser.Feed(buffer[:n])
			for _, raw := range chunks {
				if !processChunk(raw) {
					return
				}
			}
			if perr != nil {
				if classified := classifyHTTP200Sample(string(exchange.sample()), contentType); classified != nil {
					send(Event{Type: "error", Err: classified})
					return
				}
				if errors.Is(perr, streaming.ErrChunkTooLarge) {
					send(Event{Type: "error", Err: domain.SizeLimitError()})
					return
				}
				send(Event{Type: "error", Err: domain.TransportErrorf("%s", perr.Error())})
				return
			}
		}
		if expired {
			send(Event{Type: "error", Err: domain.TransportErrorf("upstream stream read timed out after %v", readTimeout)})
			return
		}
		if err == io.EOF {
			exchange.complete = true
			break
		}
		if err != nil {
			send(Event{Type: "error", Err: domain.TransportErrorf("HTTP request failed: %s", err.Error())})
			return
		}
	}
	recovered, ferr := parser.Finish()
	if ferr != nil {
		if classified := classifyHTTP200Sample(string(exchange.sample()), contentType); classified != nil {
			send(Event{Type: "error", Err: classified})
			return
		}
		send(Event{Type: "error", Err: domain.TransportErrorf("%s", ferr.Error())})
		return
	}
	if len(recovered) > 0 {
		// A reconstructed fragment can continue the visible text, but it
		// cannot complete a model turn or supply a usable tool invocation.
		sawContent = true
		sawFinish = false
		latestFinishReason = 0
		var thinking, answering bool
		for _, part := range recovered {
			thinking = thinking || (part.Thought && part.Text != "")
			answering = answering || (!part.Thought && part.Text != "")
		}
		requestctx.RecordOutput(ctx, thinking, answering)
		if !send(Event{Type: "finish_reason"}) || !send(Event{Type: "ordered_parts", Parts: recovered}) {
			return
		}
	}
	if !sawContent && !sawFinish {
		if classified := classifyHTTP200Sample(string(exchange.sample()), contentType); classified != nil {
			send(Event{Type: "error", Err: classified})
			return
		}
		send(Event{Type: "error", Err: domain.TransportErrorf("upstream returned no usable content or finish reason on HTTP 200")})
		return
	}
	if capture != nil && !toolInterrupted {
		capture.Finish(latestFinishReason)
	}
	failed = !sawFinish
	send(Event{Type: "done"})
}

// CountTokens signs and sends a CountTokens RPC.
func (c *Client) CountTokens(ctx context.Context, model string, contents []*wire.Content, sess SessionContext) (int, error) {
	model = strings.TrimPrefix(model, "models/")
	contentWire := make([]any, 0, len(contents))
	for _, item := range contents {
		contentWire = append(contentWire, item.ToWire())
	}
	body, err := json.Marshal([]any{"models/" + model, contentWire})
	if err != nil {
		return 0, err
	}
	proxy, err := c.Session.ResolveProxyFor(sess)
	if err != nil {
		return 0, domain.TransportErrorf("%s", err.Error())
	}
	const timeout = 60 * time.Second
	resp, err := c.Transport.Do(ctx, transport.RequestOptions{
		URL: transport.CountTokensURL, Body: body, Cookies: sess.Cookies,
		AuthUser: sess.AuthUser, Tier: sess.Tier, Proxy: proxy,
		Headers: map[string]string{
			"Content-Type":        "application/json+protobuf",
			"X-AIStudio-Visit-Id": VisitIDFor(sess),
		},
		Timeout: timeout,
	})
	if err != nil {
		return 0, upstreamResponseError(ctx, err, timeout)
	}
	c.observeSetCookies(sess.AuthFile, sess.Cookies, resp.Header)
	if resp.Status >= 200 && resp.Status < 400 && resp.Status != http.StatusOK {
		return 0, domain.TransportErrorf("Upstream CountTokens did not return a usable response.")
	}
	if resp.Status != 200 {
		return 0, classifyStatus(resp.Status, string(resp.Body), resp.Header)
	}
	if err := classifyHTTP200Sample(string(resp.Body), resp.Header.Get("Content-Type")); err != nil {
		return 0, err
	}
	text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(resp.Body)), ")]}'"))
	// Only the first field is a count. Never substitute numeric metadata,
	// negative totals, null, fractions, or a valid prefix of a broken body.
	var fields []json.RawMessage
	var total *int
	if json.Unmarshal([]byte(text), &fields) != nil || len(fields) == 0 ||
		json.Unmarshal(fields[0], &total) != nil || total == nil || *total < 0 {
		return 0, domain.TransportErrorf("Upstream CountTokens did not return a usable response.")
	}
	return *total, nil
}

// ListModels signs and sends a ListModels RPC.
func (c *Client) ListModels(ctx context.Context) ([]byte, error) {
	sess := c.Session.Context()
	if len(sess.Cookies) == 0 {
		return nil, domain.SessionExpiredf("no active account for model discovery")
	}
	proxy, err := c.Session.ResolveProxyFor(sess)
	if err != nil {
		return nil, domain.TransportErrorf("%s", err.Error())
	}
	resp, err := c.Transport.Do(ctx, transport.RequestOptions{
		URL: transport.ListModelsURL, Body: []byte("[]"), Cookies: sess.Cookies,
		AuthUser: sess.AuthUser, Tier: sess.Tier, Proxy: proxy,
		Headers: map[string]string{
			"Content-Type":        "application/json+protobuf",
			"X-AIStudio-Visit-Id": VisitIDFor(sess),
		},
		Timeout: 5 * time.Second,
	})
	if err != nil {
		return nil, domain.AsError(err)
	}
	c.observeSetCookies(sess.AuthFile, sess.Cookies, resp.Header)
	if resp.Status != 200 {
		return nil, classifyStatus(resp.Status, string(resp.Body), resp.Header)
	}
	if err := classifyHTTP200Sample(string(resp.Body), resp.Header.Get("Content-Type")); err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// ListQuotaModels signs and sends a ListQuotaModels RPC to learn shared quota buckets.
func (c *Client) ListQuotaModels(ctx context.Context) ([]byte, error) {
	sess := c.Session.Context()
	if len(sess.Cookies) == 0 {
		return nil, domain.SessionExpiredf("no active account for quota model discovery")
	}
	proxy, err := c.Session.ResolveProxyFor(sess)
	if err != nil {
		return nil, domain.TransportErrorf("%s", err.Error())
	}
	resp, err := c.Transport.Do(ctx, transport.RequestOptions{
		URL: transport.ListQuotaModelsURL, Body: []byte("[]"), Cookies: sess.Cookies,
		AuthUser: sess.AuthUser, Tier: sess.Tier, Proxy: proxy,
		Headers: map[string]string{
			"Content-Type":        "application/json+protobuf",
			"X-AIStudio-Visit-Id": VisitIDFor(sess),
		},
		Timeout: 5 * time.Second,
	})
	if err != nil {
		return nil, domain.AsError(err)
	}
	c.observeSetCookies(sess.AuthFile, sess.Cookies, resp.Header)
	if resp.Status != 200 {
		return nil, classifyStatus(resp.Status, string(resp.Body), resp.Header)
	}
	if err := classifyHTTP200Sample(string(resp.Body), resp.Header.Get("Content-Type")); err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// GetBenefitTier signs and sends a GetAiStudioBenefitTier RPC.
func (c *Client) GetBenefitTier(ctx context.Context) (string, error) {
	sess := c.Session.Context()
	proxy, err := c.Session.ResolveProxyFor(sess)
	if err != nil {
		return "", domain.TransportErrorf("%s", err.Error())
	}
	resp, err := c.Transport.Do(ctx, transport.RequestOptions{
		URL: transport.BenefitTierURL, Body: []byte("[]"), Cookies: sess.Cookies,
		AuthUser: sess.AuthUser, Tier: sess.Tier, Proxy: proxy,
		Headers: map[string]string{
			"Content-Type":        "application/json+protobuf",
			"X-AIStudio-Visit-Id": VisitIDFor(sess),
		},
		Timeout: 8 * time.Second,
	})
	if err != nil {
		return "", domain.AsError(err)
	}
	c.observeSetCookies(sess.AuthFile, sess.Cookies, resp.Header)
	if resp.Status != 200 {
		return "", classifyStatus(resp.Status, string(resp.Body), resp.Header)
	}
	if err := classifyHTTP200Sample(string(resp.Body), resp.Header.Get("Content-Type")); err != nil {
		return "", err
	}
	return transport.ParseBenefitTierResponse(string(resp.Body)), nil
}
