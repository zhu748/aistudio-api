package api

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"html/template"
	"net/http"
	"sync"
)

// publicSchema describes client-facing HTTP APIs only. Keep the offline
// HTML index and machine-readable reference backed by the same document.
//
//go:embed reference/public_openapi.json
var publicSchema []byte

const docsPage = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>AI Studio API | 接口参考</title></head><body><main><h1>AI Studio API 接口参考</h1><p>公开模型与健康检查接口。<a href="/openapi.json">下载 OpenAPI 3.1 JSON</a> 可查看请求字段与响应结构。管理面板接口不在此契约中。</p><table><thead><tr><th>方法</th><th>路径</th><th>用途</th></tr></thead><tbody>{{range $path,$ops := .Paths}}{{range $method,$op := $ops}}<tr><td><code>{{$method}}</code></td><td><code>{{$path}}</code></td><td>{{$op.Summary}}</td></tr>{{end}}{{end}}</tbody></table></main></body></html>`

var docsHTML = sync.OnceValues(func() ([]byte, error) {
	var doc struct {
		Paths map[string]map[string]struct{ Summary string }
	}
	if err := json.Unmarshal(publicSchema, &doc); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := template.Must(template.New("docs").Parse(docsPage)).Execute(&b, doc); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
})

func registerPublicDocs(mux *http.ServeMux) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		var data []byte
		if r.URL.Path == "/openapi.json" {
			w.Header().Set("Content-Type", "application/json")
			data = publicSchema
		} else {
			var err error
			data, err = docsHTML()
			if err != nil {
				http.Error(w, "Cannot display reference", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		}
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	}
	for _, p := range []string{"/docs", "/redoc", "/openapi.json"} {
		mux.HandleFunc(p, handler)
	}
}
