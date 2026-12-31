package modules

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"server-go/common"
	"server-go/database"
	discord_utils "server-go/modules/discord"
	"server-go/modules/identitycache"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/state"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

// This test runs only against an explicitly provided, throwaway local PostgreSQL.
// It uses an isolated schema and a fake Discord REST server, never a real bot.
func TestDiscordLeaderboardCacheIntegration(t *testing.T) {
	dsn := os.Getenv("REVIEWDB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set REVIEWDB_TEST_POSTGRES_DSN for local PostgreSQL integration test")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Hostname() != "localhost" && parsed.Hostname() != "127.0.0.1") {
		t.Fatal("integration test requires a local PostgreSQL")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("reviewdb_identity_test_%d", time.Now().UnixNano())
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	db.SetMaxOpenConns(1)
	oldDB := database.DB
	database.DB = db
	oldCache := discordIdentityCache
	oldState := discord_utils.ArikawaState
	oldEndpoint := api.EndpointUsers
	oldLastRefresh := userCacheLastRefresh
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = db.Close()
		database.DB = oldDB
		discordIdentityCache = oldCache
		discord_utils.ArikawaState = oldState
		api.EndpointUsers = oldEndpoint
		userCacheLastRefresh = oldLastRefresh
		common.SetOptedOutUsers(nil)
	})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("SQL %s: %v", query, err)
		}
	}
	exec("CREATE SCHEMA " + schema)
	exec("SET search_path TO " + schema)
	exec("CREATE TABLE users (id serial PRIMARY KEY, discord_id numeric UNIQUE, username text, avatar_url text, opted_out boolean NOT NULL DEFAULT false, ip_hash text)")
	exec("CREATE TABLE reviews (id serial PRIMARY KEY, profile_id numeric, type integer)")
	if err := database.UpdateDB(); err != nil {
		t.Fatalf("schema migration: %v", err)
	}

	const known = "123456789012345670"
	const unknown = "123456789012345671"
	const missing = "123456789012345672"
	const optedOut = "123456789012345673"
	const manual = "123456789012345674"
	const legacy = "123456789012345675"
	const arbitrary = "123456789012345676"
	exec("INSERT INTO users (discord_id, username, avatar_url, opted_out) VALUES (?, ?, ?, false), (?, ?, ?, true)",
		known, "registered", "registered-avatar", optedOut, "private", "private-avatar")
	exec("INSERT INTO manual_opt_outs (discord_id) VALUES (?)", manual)
	common.SetOptedOutUsers([]string{legacy})
	for i, item := range []string{known, unknown, missing, optedOut, manual, legacy} {
		for range 8 - i {
			exec("INSERT INTO reviews (profile_id, type) VALUES (?, 0)", item)
		}
	}

	var requests atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !strings.HasPrefix(r.URL.Path, "/api/v9/users/") {
			t.Errorf("unexpected Discord endpoint %s", r.URL.Path)
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/v9/users/")
		w.Header().Set("Content-Type", "application/json")
		if id == missing {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 10013, "message": "Unknown User"})
			return
		}
		if id != unknown && id != arbitrary {
			t.Errorf("unexpected Discord lookup for %s", id)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "username": "discord-" + id, "discriminator": "0", "avatar": "abc",
		})
	}))
	defer mock.Close()
	discord_utils.ArikawaState = state.New("Bot test-only")
	api.EndpointUsers = mock.URL + "/api/v9/users/"
	resetCache := func() {
		discordIdentityCache = identitycache.New(loadDiscordIdentity, identitycache.Options{
			Capacity: 100, MaxConcurrent: 2, Timeout: 5 * time.Second,
			StaleTTL: discordIdentityStale, RateBackoff: time.Second,
		})
	}
	resetCache()

	if err := RefreshUserCache(); err != nil {
		t.Fatalf("rank refresh: %v", err)
	}
	// Registered users must win even if an old externally cached identity exists.
	exec("INSERT INTO discord_identity_cache (discord_id, username, avatar_url, fetched_at, retry_after, missing) VALUES (?, ?, ?, now(), now(), false)", known, "wrong", "wrong")
	ranked, err := GetLeaderboard()
	if err != nil || len(ranked) != 3 || ranked[0].Username != "registered" || ranked[1].Username != "Unknown User" || !ranked[1].IdentityManaged {
		t.Fatalf("initial ranks: %+v, %v", ranked, err)
	}
	if requests.Load() != 0 {
		t.Fatal("leaderboard fetched Discord synchronously")
	}

	refreshLeaderboardIdentities()
	if requests.Load() != 2 {
		t.Fatalf("worker queried %d users, want only the two public unknowns", requests.Load())
	}
	ranked, err = GetLeaderboard()
	if err != nil || len(ranked) != 3 || ranked[1].Username != "discord-"+unknown || ranked[2].Username != "Unknown User" || ranked[1].Count != 7 || ranked[1].AvatarURL == "" {
		t.Fatalf("enriched ranks: %+v, %v", ranked, err)
	}
	refreshLeaderboardIdentities()
	resetCache() // Simulate a process restart: positive and negative identities persist.
	if identity, err := GetDiscordIdentity(ctx, unknown); err != nil || identity.Username != ranked[1].Username {
		t.Fatalf("persisted profile identity: %+v, %v", identity, err)
	}
	if _, err := GetDiscordIdentity(ctx, missing); !errors.Is(err, identitycache.ErrNotFound) {
		t.Fatalf("definite 404 not restored: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatal("repeated ranking / profile requests re-fetched Discord")
	}

	for range 2 {
		if _, err := GetDiscordIdentity(ctx, arbitrary); err != nil {
			t.Fatalf("arbitrary profile lookup: %v", err)
		}
	}
	var persisted int
	if err := db.NewRaw("SELECT count(*) FROM discord_identity_cache WHERE discord_id = ?", arbitrary).Scan(ctx, &persisted); err != nil || persisted != 0 {
		t.Fatalf("cold arbitrary ID grew persistent cache: %d %v", persisted, err)
	}
	if requests.Load() != 3 {
		t.Fatal("arbitrary lookup did not use bounded cache")
	}
	// Opt-out is consulted live, regardless of cached identity/rank TTL.
	common.SetOptedOutUsers([]string{legacy, unknown})
	ranked, err = GetLeaderboard()
	if err != nil || len(ranked) != 2 {
		t.Fatalf("opt-out ignored cached identity: %+v %v", ranked, err)
	}
	// The rank refresh prunes expired/out-of-ranking persistent identities.
	exec("DELETE FROM reviews WHERE profile_id = ?", unknown)
	if err := RefreshUserCache(); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw("SELECT count(*) FROM discord_identity_cache WHERE discord_id = ?", unknown).Scan(ctx, &persisted); err != nil || persisted != 0 {
		t.Fatalf("rank refresh failed to prune identity: %d %v", persisted, err)
	}
}
