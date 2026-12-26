package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMergeLogsOrdersByTimestampAndFilters(t *testing.T) {
	stdout := "2026-12-26T14:00:03.000000000Z c\n2026-12-26T14:00:02.000000000Z b job_id=7\n"
	stderr := "2026-12-26T14:00:01.000000000Z a job_id=7\n2026-12-26T14:00:04.000000000Z d\n"

	all := mergeLogs(stdout, stderr, "")
	if len(all) != 4 || !strings.Contains(all[0], " a ") || !strings.Contains(all[3], " d") {
		t.Fatalf("ordre inattendu : %v", all)
	}

	filtered := mergeLogs(stdout, stderr, "job_id=7")
	if len(filtered) != 2 || !strings.Contains(filtered[0], " a ") || !strings.Contains(filtered[1], " b ") {
		t.Fatalf("filtre inattendu : %v", filtered)
	}
}

// session démarre un serveur et un client reliés en mémoire, sans processus ni réseau MCP.
func session(t *testing.T, apiURL string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := newServer(apiURL).Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })

	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s : %v", name, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func TestGetJob(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jobs/7" {
			w.Write([]byte(`{"job_id":7,"filename":"a.mp4","status":"DONE"}` + "\n"))
			return
		}
		http.Error(w, `{"error":"job not found"}`, http.StatusNotFound)
	}))
	defer api.Close()

	cs := session(t, api.URL)

	if text, isErr := call(t, cs, "get_job", map[string]any{"id": 7}); isErr || !strings.Contains(text, `"status":"DONE"`) {
		t.Fatalf("job 7 : %q (erreur=%v)", text, isErr)
	}
	if text, isErr := call(t, cs, "get_job", map[string]any{"id": 99}); !isErr || !strings.Contains(text, "HTTP 404") {
		t.Fatalf("job 99 : %q (erreur=%v)", text, isErr)
	}
	if _, isErr := call(t, cs, "get_job", map[string]any{"id": -1}); !isErr {
		t.Fatal("un id negatif doit etre refuse")
	}
}

func TestGetJobAPIUnreachable(t *testing.T) {
	cs := session(t, "http://127.0.0.1:1")
	if text, isErr := call(t, cs, "get_job", map[string]any{"id": 1}); !isErr || !strings.Contains(text, "injoignable") {
		t.Fatalf("attendu une erreur 'injoignable' : %q (erreur=%v)", text, isErr)
	}
}

func TestGetLogs(t *testing.T) {
	var gotService string
	var gotLines int
	runDockerLogs = func(_ context.Context, service string, lines int) (string, string, error) {
		gotService, gotLines = service, lines
		return "2026-12-26T14:00:02.000000000Z b\n", "2026-12-26T14:00:01.000000000Z a\n", nil
	}

	cs := session(t, "http://unused")

	text, isErr := call(t, cs, "get_logs", map[string]any{"service": "video_segmenter"})
	if isErr || gotService != "video_segmenter" || gotLines != defaultLines || !strings.HasPrefix(text, "2026-12-26T14:00:01") {
		t.Fatalf("logs : %q service=%q lines=%d erreur=%v", text, gotService, gotLines, isErr)
	}

	for name, args := range map[string]map[string]any{
		"service inconnu":    {"service": "postgres"},
		"lines trop grand":   {"service": "video_segmenter", "lines": 501},
		"lines negatif":      {"service": "video_segmenter", "lines": -3},
		"contains trop long": {"service": "video_segmenter", "contains": strings.Repeat("x", 101)},
	} {
		if _, isErr := call(t, cs, "get_logs", args); !isErr {
			t.Errorf("%s : doit etre refuse", name)
		}
	}

	runDockerLogs = func(context.Context, string, int) (string, string, error) {
		return "", "Cannot connect to the Docker daemon", errors.New("exit status 1")
	}
	if text, isErr := call(t, cs, "get_logs", map[string]any{"service": "video_segmenter"}); !isErr || !strings.Contains(text, "Docker daemon") {
		t.Fatalf("erreur docker : %q (erreur=%v)", text, isErr)
	}
}
