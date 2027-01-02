package aistudio

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// NativeWorker 将单个账户的 SpiderMonkey WAA runtime 适配为受保护请求 preparer
type NativeWorker struct {
	accountID   string
	runtime     workerRuntime
	operationMu sync.Mutex
	stateMu     sync.RWMutex
	state       WorkerState
}

var _ ProtectedPreparer = (*NativeWorker)(nil)
var _ ProtocolHeaderProvider = (*NativeWorker)(nil)

// Prepare 生成 fresh proof 并写入请求指定的 WAA field（或直接使用 request.Proof）
func (worker *NativeWorker) Prepare(ctx context.Context, request ProtectedRequest) (PreparedProtectedRequest, error) {
	proof := request.Proof
	var headers http.Header
	var err error
	if proof == "" {
		if request.ProofField <= 0 {
			rt := worker.currentRuntime()
			if rt == nil {
				return PreparedProtectedRequest{}, fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
			}
			headers, err = rt.ProtocolHeaders(ctx)
			if err != nil {
				return PreparedProtectedRequest{}, err
			}
			return PreparedProtectedRequest{Body: request.Body, Headers: headers, PagePrompt: request.PagePrompt}, nil
		}
		proof, headers, err = worker.prepareProof(ctx, request)
		if err != nil {
			return PreparedProtectedRequest{}, err
		}
	} else {
		rt := worker.currentRuntime()
		if rt == nil {
			return PreparedProtectedRequest{}, fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
		}
		headers, err = rt.ProtocolHeaders(ctx)
		if err != nil {
			return PreparedProtectedRequest{}, err
		}
	}
	body := request.Body
	if request.ProofField > 0 {
		start, end, spanErr := arrayElementSpan(request.Body, request.ProofField-1)
		if spanErr != nil || start < 0 || end < start || end > len(request.Body) {
			if spanErr == nil {
				spanErr = fmt.Errorf("元素边界无效 [%d:%d]", start, end)
			}
			return PreparedProtectedRequest{}, fmt.Errorf("受保护请求缺少 WAA field %d: %w", request.ProofField, spanErr)
		}
		encoded, _ := json.Marshal(proof)
		patched := make([]byte, 0, len(request.Body)-(end-start)+len(encoded))
		patched = append(append(append(patched, request.Body[:start]...), encoded...), request.Body[end:]...)
		body = patched
	}
	return PreparedProtectedRequest{Body: body, Headers: headers, Proof: proof, PagePrompt: request.PagePrompt}, nil
}

func (worker *NativeWorker) prepareProof(ctx context.Context, request ProtectedRequest) (string, http.Header, error) {
	digest := sha256.Sum256([]byte(request.Prompt))
	digestHex := fmt.Sprintf("%x", digest)
	worker.operationMu.Lock()
	defer worker.operationMu.Unlock()
	rt := worker.currentRuntime()
	if rt == nil {
		return "", nil, fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
	}
	worker.setPhase(WorkerBusy)

	var proof string
	var err error
	switch {
	case request.FunctionResult != "":
		rounds := max(1, request.SubmitRounds)
		proof, err = rt.SubmitProof(ctx, digestHex, request.FunctionResult, rounds)
	case request.Rerun:
		rounds := max(1, request.RerunRounds)
		proof, err = rt.RerunProof(ctx, digestHex, rounds)
	case strings.HasSuffix(request.URL, "/GenerateContent") && request.PagePrompt != "":
		proof, err = rt.RunProof(ctx, digestHex, request.PagePrompt)
	default:
		proof, err = rt.Proof(ctx, digestHex, request.PagePrompt)
	}
	var headers http.Header
	if err == nil {
		headers, err = rt.ProtocolHeaders(ctx)
	}
	if err != nil {
		if ctx.Err() != nil {
			worker.setPhase(WorkerReady)
		} else {
			worker.setPhase(WorkerFailed)
		}
		return "", nil, err
	}
	worker.setPhase(WorkerReady)
	return proof, headers, nil
}

// ProofByDigest 直接使用给定的 SHA-256 digest 与页面提示词生成 fresh WAA proof 与公共头
func (worker *NativeWorker) ProofByDigest(ctx context.Context, digest, page string) (string, http.Header, error) {
	worker.operationMu.Lock()
	defer worker.operationMu.Unlock()
	rt := worker.currentRuntime()
	if rt == nil {
		return "", nil, fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
	}
	worker.setPhase(WorkerBusy)
	proof, err := rt.Proof(ctx, digest, page)
	var headers http.Header
	if err == nil {
		headers, err = rt.ProtocolHeaders(ctx)
	}
	if err != nil {
		if ctx.Err() != nil {
			worker.setPhase(WorkerReady)
		} else {
			worker.setPhase(WorkerFailed)
		}
		return "", nil, err
	}
	worker.setPhase(WorkerReady)
	return proof, headers, nil
}

// arrayElementSpan 返回紧凑 JSON 顶层数组第 index 个元素的字节范围
func arrayElementSpan(body []byte, index int) (int, int, error) {
	if index < 0 {
		return 0, 0, fmt.Errorf("无效的元素索引 %d", index)
	}
	depth, element, start := 0, 0, -1
	inString, escaped, seenRoot := false, false, false
	for position, char := range body {
		if inString {
			switch {
			case escaped:
				escaped = false
			case char == '\\':
				escaped = true
			case char == '"':
				inString = false
			}
			continue
		}
		switch char {
		case ' ', '\t', '\r', '\n':
			continue
		case '"':
			if !seenRoot {
				return 0, 0, fmt.Errorf("JSON 顶层不是数组")
			}
			inString = true
		case '[':
			if !seenRoot {
				seenRoot = true
			}
			depth++
			if depth == 1 {
				continue
			}
		case '{':
			if !seenRoot {
				return 0, 0, fmt.Errorf("JSON 顶层不是数组")
			}
			depth++
		case ']', '}':
			if depth == 0 {
				return 0, 0, fmt.Errorf("JSON 顶层数组语法无效")
			}
			depth--
			if depth == 0 {
				if char != ']' {
					return 0, 0, fmt.Errorf("JSON 顶层不是数组")
				}
				if element == index && start >= 0 {
					return start, position, nil
				}
				if element == index {
					return 0, 0, fmt.Errorf("顶层数组第 %d 个元素为空槽", index)
				}
				return 0, 0, fmt.Errorf("顶层数组只有 %d 个元素", element+1)
			}
		case ',':
			if depth == 1 {
				if element == index {
					if start < 0 {
						return 0, 0, fmt.Errorf("顶层数组第 %d 个元素为空槽", index)
					}
					return start, position, nil
				}
				element++
				start = -1
				continue
			}
		default:
			if !seenRoot {
				return 0, 0, fmt.Errorf("JSON 顶层不是数组")
			}
		}
		if depth >= 1 && element == index && start < 0 {
			start = position
		}
	}
	return 0, 0, fmt.Errorf("JSON 顶层数组不完整")
}

const (
	pageCountTokensDelayMin  = 1970 * time.Millisecond
	pageCountTokensDelaySpan = 180 * time.Millisecond
)

func pageCountTokensDelay() time.Duration {
	return pageCountTokensDelayMin + rand.N(pageCountTokensDelaySpan)
}

// SendProtected 经账户 WAA runtime 流式发送已准备的请求
func (worker *NativeWorker) SendProtected(ctx context.Context, request ProtectedRequest) (*RPCResponse, error) {
	if body, delay, ok := countTokensBody(request); ok {
		ctx = camoufoxnative.WithFollowUp(ctx, camoufoxnative.FollowUp{URL: makerSuiteRPCURL + "CountTokens", Body: body, Delay: delay})
	}
	headers := request.Headers
	if strings.HasSuffix(request.URL, "/GenerateContent") {
		headers = headers.Clone()
		headers.Set("Priority", "u=0")
	}
	rt := worker.currentRuntime()
	if rt == nil {
		return nil, fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
	}
	response, err := rt.SendProtected(ctx, request.URL, headers, request.Body)
	if err != nil {
		if ctx.Err() == nil {
			worker.markFailedIfOpen()
		}
		return nil, err
	}
	return &RPCResponse{
		StatusCode: response.StatusCode,
		Header:     response.Header,
		Body:       response.Body,
		Proof:      request.Proof,
	}, nil
}

func countTokensBody(generate ProtectedRequest) ([]byte, time.Duration, bool) {
	if !strings.HasSuffix(generate.URL, "/GenerateContent") || generate.PagePrompt == "" {
		return nil, 0, false
	}
	model := strings.TrimSpace(generate.Model)
	if model == "" {
		var fields []json.RawMessage
		if json.Unmarshal(generate.Body, &fields) != nil || len(fields) == 0 || json.Unmarshal(fields[0], &model) != nil {
			return nil, 0, false
		}
	}
	if model == "" {
		return nil, 0, false
	}
	body, err := json.Marshal([]any{model, []any{[]any{[]any{[]any{nil, generate.PagePrompt}}, "user"}}})
	return body, pageCountTokensDelay(), err == nil
}

// BrowserStorageState 返回账户 WAA runtime 当前 Cookie 状态
func (worker *NativeWorker) BrowserStorageState(ctx context.Context) (StorageState, error) {
	rt := worker.currentRuntime()
	if rt == nil {
		return StorageState{}, fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
	}
	if state, err := rt.StorageState(ctx); err == nil {
		return state, nil
	}
	encoded, err := rt.StorageCookies(ctx)
	if err != nil {
		return StorageState{}, err
	}
	var cookies []StateCookie
	if err := json.Unmarshal(encoded, &cookies); err != nil {
		return StorageState{}, fmt.Errorf("解析浏览器 Cookie: %w", err)
	}
	state := StorageState{Cookies: cookies}
	if err := state.Validate(); err != nil {
		return StorageState{}, err
	}
	return state, nil
}

// ProtocolHeaders 返回当前账户官网请求的动态公共头
func (worker *NativeWorker) ProtocolHeaders(ctx context.Context, _ string) (http.Header, error) {
	rt := worker.currentRuntime()
	if rt == nil {
		return nil, fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
	}
	return rt.ProtocolHeaders(ctx)
}

// PageCatalog 返回账户当前页面载入时目录与标志数据
func (worker *NativeWorker) PageCatalog() camoufoxnative.PageCatalog {
	rt := worker.currentRuntime()
	if rt == nil {
		return camoufoxnative.PageCatalog{}
	}
	return rt.PageCatalog()
}

// MergeSetCookieHeaders 合并外部响应 Set-Cookie
func (worker *NativeWorker) MergeSetCookieHeaders(ctx context.Context, headers []string, requestURL string) error {
	rt := worker.currentRuntime()
	if rt == nil {
		return fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
	}
	return rt.MergeSetCookieHeaders(ctx, headers, requestURL)
}

// Reload 重新载入页面
func (worker *NativeWorker) Reload(ctx context.Context) error {
	worker.operationMu.Lock()
	defer worker.operationMu.Unlock()
	current := worker.currentRuntime()
	if current == nil {
		return fmt.Errorf("SpiderMonkey WAA runtime 已关闭")
	}
	next, err := current.Reload(ctx)
	if err != nil {
		return err
	}
	worker.stateMu.Lock()
	old := worker.runtime
	worker.runtime = next
	worker.state.Phase = WorkerReady
	worker.stateMu.Unlock()
	if old != nil && old != next {
		_ = old.Close()
	}
	return nil
}

// State 返回账户 WAA runtime 状态
func (worker *NativeWorker) State() WorkerState {
	worker.stateMu.RLock()
	defer worker.stateMu.RUnlock()
	return worker.state
}

// Close 关闭账户 WAA runtime
func (worker *NativeWorker) Close() error {
	worker.operationMu.Lock()
	defer worker.operationMu.Unlock()
	worker.setPhase(WorkerClosing)
	rt := worker.currentRuntime()
	if rt == nil {
		worker.setPhase(WorkerClosed)
		return nil
	}
	err := rt.Close()
	if err == nil {
		worker.setPhase(WorkerClosed)
	}
	return err
}

func (worker *NativeWorker) currentRuntime() workerRuntime {
	worker.stateMu.RLock()
	defer worker.stateMu.RUnlock()
	return worker.runtime
}

func (worker *NativeWorker) markFailedIfOpen() {
	worker.stateMu.Lock()
	defer worker.stateMu.Unlock()
	if worker.state.Phase == WorkerClosing || worker.state.Phase == WorkerClosed {
		return
	}
	worker.state.Phase = WorkerFailed
}

func (worker *NativeWorker) setPhase(phase WorkerPhase) {
	worker.stateMu.Lock()
	defer worker.stateMu.Unlock()
	worker.state.Phase = phase
}
