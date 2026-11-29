// Write-once object store. The API exposes only create and read. There is no
// update, no delete and no overwrite: a repeated key returns 409. Objects are
// made read-only on disk and chained with sha256(prev_hash || content), so an
// operator can detect modification or removal of any earlier object.
package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type wormState struct {
	mu   sync.Mutex
	root string
	cfg  Config
}

func (s *wormState) chainPath() string { return filepath.Join(s.root, "chain.jsonl") }

func (s *wormState) headHash() string {
	data, err := os.ReadFile(s.chainPath())
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 0 {
		return ""
	}
	var last struct {
		Hash string `json:"hash"`
	}
	if json.Unmarshal([]byte(lines[len(lines)-1]), &last) != nil {
		return ""
	}
	return last.Hash
}

func safeObjectPart(v string) (string, error) {
	v = safeName(v)
	if v == "" || v == "." || v == ".." || strings.Contains(v, "/") {
		return "", fmt.Errorf("invalid object part %q", v)
	}
	return v, nil
}

// RunWormStore serves the governance-plane immutable object store.
func RunWormStore(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	root := filepath.Join(cfg.DataDir, "worm")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	state := &wormState{root: root, cfg: cfg}

	mux.HandleFunc("PUT /v1/objects/{bucket}/{key}", func(w http.ResponseWriter, r *http.Request) {
		bucket, err := safeObjectPart(r.PathValue("bucket"))
		if err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		key, err := safeObjectPart(r.PathValue("key"))
		if err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		content, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		dir := filepath.Join(root, bucket)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		path := filepath.Join(dir, key)
		state.mu.Lock()
		defer state.mu.Unlock()
		if _, err := os.Stat(path); err == nil {
			WriteJSON(w, http.StatusConflict, map[string]string{"error": "object already exists; WORM forbids overwrite"})
			return
		}
		if err := os.WriteFile(path, content, 0o444); err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		_ = os.Chmod(path, 0o444)
		prev := state.headHash()
		sum := sha256.Sum256([]byte(prev + string(content)))
		hash := hex.EncodeToString(sum[:])
		record := map[string]any{
			"bucket": bucket, "key": key, "prev_hash": prev, "hash": hash,
			"bytes": len(content), "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		}
		line, _ := json.Marshal(record)
		f, err := os.OpenFile(state.chainPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
		EmitEvent(cfg, "worm.object_created", record)
		WriteJSON(w, http.StatusCreated, record)
	})

	mux.HandleFunc("GET /v1/objects/{bucket}/{key}", func(w http.ResponseWriter, r *http.Request) {
		bucket, err := safeObjectPart(r.PathValue("bucket"))
		if err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		key, err := safeObjectPart(r.PathValue("key"))
		if err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		data, err := os.ReadFile(filepath.Join(root, bucket, key))
		if err != nil {
			WriteJSON(w, http.StatusNotFound, map[string]string{"error": "object not found"})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"content": string(data)})
	})

	mux.HandleFunc("GET /v1/objects/{bucket}", func(w http.ResponseWriter, r *http.Request) {
		bucket, err := safeObjectPart(r.PathValue("bucket"))
		if err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		entries, err := os.ReadDir(filepath.Join(root, bucket))
		if err != nil {
			WriteJSON(w, http.StatusOK, map[string]any{"objects": []string{}, "head_hash": state.headHash()})
			return
		}
		names := []string{}
		for _, entry := range entries {
			if !entry.IsDir() {
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		WriteJSON(w, http.StatusOK, map[string]any{"objects": names, "head_hash": state.headHash()})
	})

	Heartbeat(cfg)
	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}
