package harness

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// RunArtifact owns published artifacts. Publishing is an explicit step:
// sandbox writes stay in tmpfs and disappear with the container unless policy
// approves a publish. Artifacts live in PostgreSQL when a DSN is configured.
func RunArtifact(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	root := filepath.Join(cfg.DataDir, "artifacts")

	mux.HandleFunc("POST /v1/artifacts", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"session_id"`
			Name      string `json:"name"`
			Content   string `json:"content"`
		}
		if err := ReadJSON(r, &req); err != nil || req.Name == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
			return
		}
		if len(req.Content) > 1<<20 {
			WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "artifact exceeds 1 MiB"})
			return
		}
		session := safeName(req.SessionID)
		name := safeName(req.Name)
		id := session + "__" + name
		if s := ActiveStore(); s != nil {
			if err := s.PutArtifact(r.Context(), id, session, name, req.Content); err != nil {
				WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		} else {
			dir := filepath.Join(root, session)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(req.Content), 0o644); err != nil {
				WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		}
		EmitEvent(cfg, "artifact.published", map[string]any{"session_id": session, "id": id})
		Audit(r.Context(), cfg, "artifact.published", map[string]any{"session_id": session, "id": id})
		WriteJSON(w, http.StatusCreated, map[string]any{"id": id, "published": true})
	})

	mux.HandleFunc("GET /v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.SplitN(r.PathValue("id"), "__", 2)
		if len(parts) != 2 {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "malformed artifact id"})
			return
		}
		if s := ActiveStore(); s != nil {
			content, err := s.GetArtifact(r.Context(), r.PathValue("id"))
			if err != nil {
				WriteJSON(w, http.StatusNotFound, map[string]string{"error": "artifact not found"})
				return
			}
			WriteJSON(w, http.StatusOK, map[string]any{"content": content})
			return
		}
		data, err := os.ReadFile(filepath.Join(root, safeName(parts[0]), safeName(parts[1])))
		if err != nil {
			WriteJSON(w, http.StatusNotFound, map[string]string{"error": "artifact not found"})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"content": string(data)})
	})

	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}
