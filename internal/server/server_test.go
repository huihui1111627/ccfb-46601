package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"clockmerge/internal/rdb"
)

func contextWithTimeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 100*time.Millisecond)
}

func newTestServer() *Server {
	return New(rdb.NewDB(), []byte("<!doctype html><title>ok</title>"))
}

func postJSON(t *testing.T, h http.Handler, path string, body any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s 状态码 %d: %s", path, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	return out
}

func TestExecMergeEndToEnd(t *testing.T) {
	s := newTestServer()
	h := s.Routes()
	postJSON(t, h, "/api/exec", map[string]any{"sql": `
		CREATE TABLE clocks (id INTEGER NOT NULL, name TEXT NOT NULL, status TEXT NOT NULL, beats INTEGER NOT NULL DEFAULT 0);
		CREATE UNIQUE INDEX ux_id ON clocks(id);
		INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',10),(2,'南门','OK',20);
	`, "session": "t1"})

	resp := postJSON(t, h, "/api/exec", map[string]any{"sql": `
		MERGE INTO clocks AS t
		USING (VALUES (1,'北门','DEAD',11),(3,'东门','OK',1)) AS s(id,name,status,beats)
		ON t.id = s.id
		WHEN MATCHED AND s.status = 'DEAD' THEN UPDATE SET status = s.status, beats = s.beats
		WHEN NOT MATCHED THEN INSERT (id,name,status,beats) VALUES (s.id,s.name,s.status,s.beats)
		WHEN NOT MATCHED BY SOURCE THEN UPDATE SET status = 'LOST'
		RETURNING id, $action;
	`, "session": "t2"})

	results, ok := resp["results"].([]any)
	if !ok || len(results) != 1 {
		t.Fatalf("应有 1 条结果，得到 %v", resp)
	}
	r0 := results[0].(map[string]any)
	if r0["error"] != nil {
		t.Fatalf("MERGE 不应报错: %v", r0["error"])
	}
	plan := r0["plan"].(map[string]any)
	traces := plan["traces"].([]any)
	if len(traces) != 3 {
		t.Fatalf("应有 3 条轨迹（2 来源 + 1 BY SOURCE），得到 %d", len(traces))
	}
	// RETURNING 应返回 3 行且带动作
	rows := r0["rows"].([]any)
	if len(rows) != 3 {
		t.Fatalf("RETURNING 应返回 3 行，得到 %d", len(rows))
	}
	actions := map[string]bool{}
	for _, row := range rows {
		rv := row.([]any)
		actions[rv[1].(string)] = true
	}
	if !actions["UPDATE"] || !actions["INSERT"] {
		t.Fatalf("动作应含 UPDATE 和 INSERT，得到 %v", actions)
	}

	// 表快照接口
	tables := resp["tables"].([]any)
	found := false
	for _, tb := range tables {
		m := tb.(map[string]any)
		if m["name"] == "CLOCKS" {
			found = true
			if m["rowCount"].(float64) != 3 {
				t.Fatalf("合并后应有 3 行，得到 %v", m["rowCount"])
			}
		}
	}
	if !found {
		t.Fatal("快照里找不到 CLOCKS 表")
	}
}

func TestExecErrorIsStructured(t *testing.T) {
	s := newTestServer()
	h := s.Routes()
	resp := postJSON(t, h, "/api/exec", map[string]any{"sql": "CREATE TABLE t (a INTEGER NOT NULL); INSERT INTO t(a) VALUES (NULL);"})
	results := resp["results"].([]any)
	// 多语句在失败处停止：最后一条结果带结构化错误。
	last := results[len(results)-1].(map[string]any)
	errObj, ok := last["error"].(map[string]any)
	if !ok {
		t.Fatalf("最后一条结果应带错误，得到 %v", last)
	}
	if errObj["code"] != rdb.CodeNotNull {
		t.Fatalf("应返回 NOT NULL 错误码，得到 %v", errObj["code"])
	}
	if !strings.Contains(errObj["message"].(string), "NOT NULL") {
		t.Fatalf("错误消息应说明 NOT NULL，得到 %v", errObj["message"])
	}
	if resp["fatal"] == nil {
		t.Fatal("顶层应回传 fatal 消息")
	}
}

func TestDryRunDoesNotMutate(t *testing.T) {
	s := newTestServer()
	h := s.Routes()
	postJSON(t, h, "/api/exec", map[string]any{"sql": "CREATE TABLE t (id INTEGER NOT NULL); CREATE UNIQUE INDEX ux ON t(id);"})
	resp := getJSON(t, h, "/api/tables")
	_ = resp
	dr := postJSON(t, h, "/api/exec", map[string]any{
		"sql": "INSERT INTO t(id) VALUES (1);", "dryRun": true,
	})
	r0 := dr["results"].([]any)[0].(map[string]any)
	if r0["plan"] == nil {
		t.Fatal("dryRun 应返回计划")
	}
	tables := dr["tables"].([]any)
	for _, tb := range tables {
		if tb.(map[string]any)["name"] == "T" && tb.(map[string]any)["rowCount"].(float64) != 0 {
			t.Fatal("dryRun 不得落库")
		}
	}
}

func getJSON(t *testing.T, h http.Handler, path string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s 状态码 %d", path, rec.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	return out
}

func TestResetAndIndex(t *testing.T) {
	s := newTestServer()
	h := s.Routes()
	// 根路径托管网页
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
		t.Fatalf("根路径应返回网页，得到 %d", rec.Code)
	}
	postJSON(t, h, "/api/exec", map[string]any{"sql": "CREATE TABLE t (a INTEGER NOT NULL);"})
	postJSON(t, h, "/api/reset", map[string]any{})
	resp := getJSON(t, h, "/api/tables")
	if tb, ok := resp["tables"].([]any); ok && len(tb) != 0 {
		t.Fatal("重置后应无表")
	}
}

func TestSSEEvents(t *testing.T) {
	s := newTestServer()
	h := s.Routes()
	postJSON(t, h, "/api/exec", map[string]any{"sql": "CREATE TABLE t (a INTEGER NOT NULL);", "session": "sse-test"})

	req := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	rec := httptest.NewRecorder()
	// 用带超时的 context 模拟客户端断开
	ctx, cancel := contextWithTimeout()
	defer cancel()
	req = req.WithContext(ctx)
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, "event: ready") {
		t.Fatalf("SSE 应先发 ready 事件，得到 %q", body)
	}
}
