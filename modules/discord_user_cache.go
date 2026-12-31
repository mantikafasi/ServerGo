package modules

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"server-go/common"
	"server-go/database"
	"server-go/database/schemas"
	discord_utils "server-go/modules/discord"
	"server-go/modules/identitycache"
	"strconv"
	"time"

	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/utils/httputil"
)

const (
	discordIdentityTTL     = 6 * time.Hour
	discordIdentityStale   = 7 * 24 * time.Hour
	discordMissingTTL      = time.Hour
	discordIdentityBackoff = time.Minute
	discordDefaultAvatar   = "https://cdn.discordapp.com/embed/avatars/0.png"
)

var discordIdentityCache = identitycache.New(loadDiscordIdentity, identitycache.Options{
	Capacity:      4096,
	MaxConcurrent: 3,
	MinInterval:   350 * time.Millisecond,
	Timeout:       10 * time.Second,
	StaleTTL:      discordIdentityStale,
	RateBackoff:   30 * time.Second,
})

// GetDiscordIdentity is shared by the public profile endpoint and leaderboard
// refresher. Callers must check the registered users table first; that data
// (including opt-out, badges and bans) is always authoritative.
func GetDiscordIdentity(ctx context.Context, discordID string) (identitycache.Identity, error) {
	return discordIdentityCache.Get(ctx, discordID)
}

func loadDiscordIdentity(ctx context.Context, discordID string) identitycache.Result {
	now := time.Now()
	var stored schemas.DiscordIdentityCacheEntry
	var stale identitycache.Identity

	// Only leaderboard entries are persisted. Cold arbitrary profile lookups
	// are handled by the bounded memory cache and cannot grow the database.
	err := database.DB.NewSelect().Model(&stored).Where("discord_id = ?", discordID).Scan(ctx)
	if err == nil {
		if stored.FetchedAt != nil && now.Before(stored.FetchedAt.Add(discordIdentityStale)) && stored.Username != "" {
			stale = identitycache.Identity{
				Username: stored.Username, AvatarURL: stored.AvatarURL, FetchedAt: *stored.FetchedAt,
			}
		}
		if now.Before(stored.RetryAfter) {
			if stored.Missing {
				return identitycache.Result{Err: identitycache.ErrNotFound, ExpiresAt: stored.RetryAfter}
			}
			if stale.Username != "" {
				expiresAt := stored.RetryAfter
				if staleEnd := stale.FetchedAt.Add(discordIdentityStale); staleEnd.Before(expiresAt) {
					expiresAt = staleEnd
				}
				return identitycache.Result{Identity: stale, ExpiresAt: expiresAt}
			}
			return identitycache.Result{Err: identitycache.ErrBusy, ExpiresAt: stored.RetryAfter}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		log.Printf("Discord identity cache read failed: %v", err)
	}

	userID, err := strconv.ParseUint(discordID, 10, 64)
	if err != nil || userID == 0 {
		return identitycache.Result{Err: identitycache.ErrNotFound, ExpiresAt: now.Add(discordMissingTTL)}
	}

	// The REST client uses the same rate limiter as the existing Arikawa
	// session. Bypass the state cabinet to enforce our explicit identity TTL.
	user, err := discord_utils.ArikawaState.Client.WithContext(ctx).User(discord.UserID(userID))
	now = time.Now()
	if err == nil && user != nil && user.ID == discord.UserID(userID) && user.Username != "" {
		avatar := user.AvatarURL()
		if avatar == "" {
			avatar = discordDefaultAvatar
		}
		username := user.Username
		if user.Discriminator != "0" && user.Discriminator != "" {
			username += "#" + user.Discriminator
		}
		identity := identitycache.Identity{Username: username, AvatarURL: avatar, FetchedAt: now}
		result := identitycache.Result{Identity: identity, ExpiresAt: now.Add(discordIdentityTTL)}
		persistDiscordIdentity(ctx, discordID, result, false)
		return result
	}

	var httpErr *httputil.HTTPError
	if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
		result := identitycache.Result{Err: identitycache.ErrNotFound, ExpiresAt: now.Add(discordMissingTTL)}
		persistDiscordIdentity(ctx, discordID, result, true)
		return result
	}

	// A timeout, Discord outage or rate limit is not proof the user is gone.
	result := identitycache.Result{Err: identitycache.ErrBusy, ExpiresAt: now.Add(discordIdentityBackoff)}
	if errors.As(err, &httpErr) && httpErr.Status == http.StatusTooManyRequests {
		result.Err = identitycache.ErrRateLimited
	}
	persistDiscordIdentity(ctx, discordID, result, false)
	if stale.Username != "" && !errors.Is(result.Err, identitycache.ErrRateLimited) {
		result.Identity = stale
		result.Err = nil
	}
	return result
}

// Persist only identities for current ranked, unregistered, non-opted-out
// targets. A failed refresh preserves prior identity data, unless Discord
// returned a definite 404.
func persistDiscordIdentity(ctx context.Context, discordID string, result identitycache.Result, missing bool) {
	if common.IsOptedOut(discordID) || ctx.Err() != nil {
		return
	}
	var fetchedAt *time.Time
	if result.Err == nil {
		fetchedAt = &result.Identity.FetchedAt
	}
	_, err := database.DB.NewRaw(`
		INSERT INTO discord_identity_cache (discord_id, username, avatar_url, fetched_at, retry_after, missing)
		SELECT ?::numeric, ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM user_cache WHERE discord_id = ?::numeric)
			AND NOT EXISTS (SELECT 1 FROM users WHERE discord_id = ?::numeric)
			AND NOT EXISTS (SELECT 1 FROM manual_opt_outs WHERE discord_id = ?::numeric)
		ON CONFLICT (discord_id) DO UPDATE SET
			username = CASE WHEN EXCLUDED.fetched_at IS NOT NULL OR EXCLUDED.missing THEN EXCLUDED.username ELSE discord_identity_cache.username END,
			avatar_url = CASE WHEN EXCLUDED.fetched_at IS NOT NULL OR EXCLUDED.missing THEN EXCLUDED.avatar_url ELSE discord_identity_cache.avatar_url END,
			fetched_at = CASE WHEN EXCLUDED.fetched_at IS NOT NULL OR EXCLUDED.missing THEN EXCLUDED.fetched_at ELSE discord_identity_cache.fetched_at END,
			retry_after = EXCLUDED.retry_after,
			missing = CASE WHEN EXCLUDED.fetched_at IS NOT NULL OR EXCLUDED.missing THEN EXCLUDED.missing ELSE discord_identity_cache.missing END
	`, discordID, result.Identity.Username, result.Identity.AvatarURL, fetchedAt, result.ExpiresAt, missing,
		discordID, discordID, discordID).Exec(ctx)
	if err != nil {
		log.Printf("Discord identity cache write failed: %v", err)
	}
}

// Refresh only missing/stale ranked identities in the background. The shared
// cache coalesces requests from public profiles with these worker lookups.
func refreshLeaderboardIdentities() {
	var ids []string
	err := database.DB.NewSelect().TableExpr("user_cache AS c").
		ColumnExpr("c.discord_id::text").
		Join("LEFT JOIN users AS u ON u.discord_id = c.discord_id").
		Join("LEFT JOIN discord_identity_cache AS d ON d.discord_id = c.discord_id").
		Where("u.discord_id IS NULL").
		Where("(d.retry_after IS NULL OR d.retry_after <= now())").
		Where("NOT EXISTS (SELECT 1 FROM manual_opt_outs m WHERE m.discord_id = c.discord_id)").
		OrderExpr("c.rank ASC").Limit(50).
		Scan(context.Background(), &ids)
	if err != nil {
		log.Printf("Discord leaderboard identity scan failed: %v", err)
		return
	}

	for _, id := range ids {
		if common.IsOptedOut(id) {
			continue
		}
		identity, err := GetDiscordIdentity(context.Background(), id)
		if err == nil && time.Now().Before(identity.FetchedAt.Add(discordIdentityTTL)) {
			// A user may have been cached in memory before entering the top 50.
			// Persist that already-fresh identity without another Discord call.
			persistDiscordIdentity(context.Background(), id, identitycache.Result{
				Identity: identity, ExpiresAt: identity.FetchedAt.Add(discordIdentityTTL),
			}, false)
		}
		if errors.Is(err, identitycache.ErrRateLimited) {
			break
		}
	}
}
