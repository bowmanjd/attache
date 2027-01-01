package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/bowmanjd/attache/internal/websearch"
)

func (s *Server) handleWebSearch(w http.ResponseWriter, r *http.Request) {
	var req websearch.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.webSearch.Search(r.Context(), req)
	switch {
	case errors.Is(err, websearch.ErrNotConfigured):
		WriteError(w, http.StatusServiceUnavailable, "search_unavailable", err.Error(), nil)
	case errors.Is(err, websearch.ErrInvalidInput):
		WriteError(w, http.StatusBadRequest, "invalid_input", err.Error(), nil)
	case err != nil:
		WriteError(w, http.StatusBadGateway, "search_failed", err.Error(), nil)
	default:
		writeJSON(w, http.StatusOK, res)
	}
}
