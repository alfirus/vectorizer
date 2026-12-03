package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// Minimal eval harness: ingest LongMemEval-style jsonl then query, score by
// recall of expected answer substring.
// Usage: go run evals/run.go -base http://localhost:8091 -file evals/data.jsonl
//
// Query path mirrors the product default: the hybrid (vector + BM25 RRF)
// pipeline with presence-not-ranking n_results=50. Gating is on presence of
// the expected substring, never on rank order.

type Record struct {
	WorkspaceID string `json:"workspace_id"`
	SessionID   string `json:"session_id"`
	Role        string `json:"role"`
	Content     string `json:"content"`
	Expected    string `json:"expected,omitempty"`
	Query       string `json:"query,omitempty"`
}

var client = &http.Client{Timeout: 120 * time.Second}

func postJSON(url string, body interface{}) (int, []byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	// The server rate-limits aggressively (per-IP token bucket); a polite
	// harness backs off and retries instead of scoring a 429 as a miss.
	var status int
	var raw []byte
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			wait := 2 * time.Second
			time.Sleep(wait)
		}
		req, err := http.NewRequest("POST", url, bytes.NewReader(b))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if key := os.Getenv("VECTORIZER_API_KEY"); key != "" {
			req.Header.Set("X-API-Key", key)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		var buf bytes.Buffer
		_, rerr := buf.ReadFrom(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			return resp.StatusCode, nil, rerr
		}
		status, raw = resp.StatusCode, buf.Bytes()
		if status != http.StatusTooManyRequests {
			return status, raw, nil
		}
		fmt.Fprintf(os.Stderr, "post %s: 429, backing off (attempt %d/5)\n", url, attempt+1)
	}
	return status, raw, nil
}

func post(base, path string, body interface{}) {
	status, _, err := postJSON(base+path, body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ingest %s: %v\n", path, err)
		return
	}
	if status != http.StatusOK && status != http.StatusCreated {
		fmt.Fprintf(os.Stderr, "ingest %s: unexpected status %d\n", path, status)
	}
}

func main() {
	base := flag.String("base", "http://localhost:8091", "vectorizer base URL")
	file := flag.String("file", "", "jsonl eval file")
	flag.Parse()
	if *file == "" {
		fmt.Fprintln(os.Stderr, "-file required")
		os.Exit(1)
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", *file, err)
		os.Exit(1)
	}
	lines := strings.Split(string(data), "\n")
	var queries []Record
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r Record
		if json.Unmarshal([]byte(line), &r) != nil {
			continue
		}
		if r.Query != "" {
			queries = append(queries, r)
			continue
		}
		post(*base, "/api/v1/messages", map[string]string{"workspace_id": r.WorkspaceID, "session_id": r.SessionID, "role": r.Role, "content": r.Content})
		time.Sleep(50 * time.Millisecond)
	}
	hit := 0
	reasoningHits := 0
	for _, q := range queries {
		// Prefer chat if available for agentic reasoning
		useChat := q.Role == "" && q.Expected != ""
		found := false
		if useChat {
			// Try dialectic chat (observer/observed), fallback to search
			status, raw, err := postJSON(*base+"/api/v1/workspaces/"+q.WorkspaceID+"/chat", map[string]string{"query": q.Query, "observed": "default"})
			if err == nil && status == http.StatusOK {
				var chatOut struct {
					Answer string `json:"answer"`
				}
				if derr := json.Unmarshal(raw, &chatOut); derr == nil {
					if strings.Contains(strings.ToLower(chatOut.Answer), strings.ToLower(q.Expected)) {
						found = true
						reasoningHits++
					}
				}
			}
		}
		if !found {
			// Hybrid path (product default) with presence-not-ranking
			// n_results=50: the gate checks recall, not rank order.
			status, raw, err := postJSON(*base+"/api/v1/messages/search", map[string]interface{}{
				"query":     q.Query,
				"n_results": 50,
				"where":     map[string]interface{}{"workspace_id": q.WorkspaceID, "hybrid": true},
			})
			if err == nil && status == http.StatusOK {
				var out struct {
					Results []struct {
						Document string `json:"document"`
					} `json:"results"`
				}
				if derr := json.Unmarshal(raw, &out); derr == nil {
					for _, r := range out.Results {
						if strings.Contains(strings.ToLower(r.Document), strings.ToLower(q.Expected)) {
							found = true
							break
						}
					}
				}
			}
		}
		if found {
			hit++
		}
		fmt.Printf("query=%q expected=%q hit=%v\n", q.Query, q.Expected, found)
		// Pacing: keep the harness a polite client on shared CI runners.
		time.Sleep(100 * time.Millisecond)
	}
	denom := len(queries)
	if denom == 0 {
		denom = 1
	}
	fmt.Printf("recall %d/%d = %.2f (reasoning-grounded %d)\n", hit, len(queries), float64(hit)/float64(denom), reasoningHits)
}
