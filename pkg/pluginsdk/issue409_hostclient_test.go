package pluginsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestIssue409_HostClientGetDoubanMetadataReleaseDateRoundTrip(t *testing.T) {
	ctx := context.Background()
	const validToken = "sdk-test-token-409"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/metadata/douban/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "缺少 metadata:read 权限"})
			return
		}
		switch r.URL.Path {
		case "/host/v1/metadata/douban/40901":
			_ = json.NewEncoder(w).Encode(DoubanMetadataResponse{
				DoubanID:    "40901",
				Title:       "星际试播剧",
				Year:        "2025",
				ReleaseDate: "2025-06-15",
				MediaType:   "tv",
			})
		case "/host/v1/metadata/douban/40902":
			_ = json.NewEncoder(w).Encode(DoubanMetadataResponse{
				DoubanID:  "40902",
				Title:     "仅年份条目",
				Year:      "2025",
				MediaType: "tv",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, validToken)

	// 1. 含 release_date 时，HostClient 正确反序列化并在二次序列化中保留 release_date
	res, err := cli.GetDoubanMetadata(ctx, "40901", "tv")
	if err != nil {
		t.Fatalf("GetDoubanMetadata(40901) failed: %v", err)
	}
	if res == nil || res.ReleaseDate != "2025-06-15" || res.Year != "2025" {
		t.Fatalf("expected release_date=2025-06-15 year=2025, got %+v", res)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal(res) failed: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("json.Unmarshal(raw) failed: %v", err)
	}
	if got, ok := payload["release_date"].(string); !ok || got != "2025-06-15" {
		t.Fatalf("expected JSON release_date=2025-06-15, got %v (raw=%s)", payload["release_date"], string(raw))
	}

	// 2. release_date 为空但 year 非空时，反序列化保持空串且 JSON 编码省略 release_date
	emptyRes, err := cli.GetDoubanMetadata(ctx, "40902", "tv")
	if err != nil {
		t.Fatalf("GetDoubanMetadata(40902) failed: %v", err)
	}
	if emptyRes == nil || emptyRes.Year != "2025" || emptyRes.ReleaseDate != "" {
		t.Fatalf("expected empty release_date with year=2025, got %+v", emptyRes)
	}
	emptyRaw, err := json.Marshal(emptyRes)
	if err != nil {
		t.Fatalf("json.Marshal(emptyRes) failed: %v", err)
	}
	var emptyPayload map[string]any
	if err := json.Unmarshal(emptyRaw, &emptyPayload); err != nil {
		t.Fatalf("json.Unmarshal(emptyRaw) failed: %v", err)
	}
	if _, exists := emptyPayload["release_date"]; exists {
		t.Fatalf("empty release_date must be omitted from JSON, got %s", string(emptyRaw))
	}
}
