package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestProfileRejectsInvalidDiscordIDBeforeDatabaseLookup(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/users/{discordid}", GetUserInfoByID)
	for _, id := range []string{"not-a-user", "0", "0000123", "18446744073709551616"} {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/users/"+id, nil))
		if res.Code != http.StatusBadRequest {
			t.Errorf("invalid discord ID %s returned %d", id, res.Code)
		}
	}
}
