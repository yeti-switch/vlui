package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

/* accessKeys is the key set the MCP endpoint's access tokens are checked
 * against: the issuer's JWKS.
 *
 * It exists instead of go-oidc's RemoteKeySet for one reason. RemoteKeySet
 * fetches the JWKS again whenever a signature fails to verify against what it
 * holds — the right thing for a login, where every token comes from the IdP,
 * and the wrong thing for an endpoint anyone can POST to: each forged token
 * would cost a request to the IdP, and an IdP that throttles them would turn
 * forgeries into 503s and idp_unavailable, the one result that means an
 * outage. So every fetch is rate-limited, and what it is for decides what its
 * failure means:
 *
 *   - A token naming a key id not seen yet — the first token, or the IdP has
 *     rotated — fetches, at most once per keysRefreshMin. If that fetch fails
 *     the IdP is unavailable, and the token cannot be judged either way: 503.
 *
 *   - A token whose key id is known but whose signature does not verify may be
 *     a forgery, or the IdP may have rotated under the same id. It fetches too,
 *     under the same limit, but a failed fetch says nothing about the token,
 *     which has already failed against a key the IdP published: 401.
 *
 *   - Keys older than keysMaxAge are fetched again in the background, so a key
 *     the IdP has withdrawn stops being trusted even if every token keeps
 *     naming it. Until a fetch succeeds the old keys stay in use: an IdP that
 *     is down should not also take down every agent that is already signed in.
 *
 * The fetch never holds the lock lookups take, so a slow JWKS endpoint stalls
 * only the requests that are waiting for it, never a token whose key is cached.
 */
type accessKeys struct {
	url string
	hc  *http.Client
	log *slog.Logger // for the background refresh, which has no caller to tell

	mu      sync.RWMutex // guards the four below
	keys    []jose.JSONWebKey
	fetched time.Time // last attempt, successful or not
	good    time.Time // last success
	lastErr error     // of the last attempt

	// fetching admits one fetch at a time; the others wait for its answer
	// rather than asking again.
	fetching sync.Mutex
}

const (
	// keysRefreshMin is how often a token may send vlui to the IdP for keys.
	keysRefreshMin = 30 * time.Second
	// keysMaxAge is how long keys are trusted before they are fetched again.
	keysMaxAge = time.Hour
)

func newAccessKeys(url string, hc *http.Client, log *slog.Logger) *accessKeys {
	return &accessKeys{url: url, hc: hc, log: log}
}

// VerifySignature implements oidc.KeySet. Its errors are wrapped by go-oidc
// with %v, so a failed fetch says "fetching keys", which verifyAccess reads as
// the IdP being unavailable.
func (k *accessKeys) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	jws, err := jose.ParseSigned(raw, signingAlgs)
	if err != nil {
		return nil, fmt.Errorf("malformed jwt: %w", err)
	}
	if len(jws.Signatures) != 1 {
		return nil, errors.New("expected exactly one signature")
	}
	kid := jws.Signatures[0].Header.KeyID

	k.refreshIfStale()

	keys, known := k.lookup(kid)
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}

	err = k.refresh(ctx)
	if known {
		// Failed against a key the IdP published. A fresh set may verify it
		// (a rotation that kept the id); a failed fetch is no reason to call
		// it anything but refused.
		if keys, _ := k.lookup(kid); err == nil {
			if payload, ok := verifyWith(jws, keys); ok {
				return payload, nil
			}
		}
		return nil, errors.New("signature does not verify with the issuer's key")
	}
	if err != nil {
		return nil, err
	}
	keys, _ = k.lookup(kid)
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}
	return nil, errors.New("signature does not verify with any of the issuer's keys")
}

// lookup returns the keys a token with this key id may be signed with, and
// whether the id is one the IdP is known to publish. A token without a key id
// is tried against every key, and counts as known once there are any.
func (k *accessKeys) lookup(kid string) ([]jose.JSONWebKey, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if kid == "" {
		return k.keys, len(k.keys) > 0
	}
	var out []jose.JSONWebKey
	for _, key := range k.keys {
		if key.KeyID == kid {
			out = append(out, key)
		}
	}
	return out, len(out) > 0
}

func verifyWith(jws *jose.JSONWebSignature, keys []jose.JSONWebKey) ([]byte, bool) {
	for _, key := range keys {
		if payload, err := jws.Verify(key); err == nil {
			return payload, true
		}
	}
	return nil, false
}

// refreshIfStale starts a background fetch when the keys have outlived
// keysMaxAge, unless one is already running. The request that noticed carries
// on with the keys it has.
//
// Stale keys stay stale until a fetch succeeds, so the age of the last success
// alone would start a fetch on every request while the IdP is failing — for
// forged tokens too. Attempts are rate-limited like every other fetch.
func (k *accessKeys) refreshIfStale() {
	if !k.dueStale() || !k.fetching.TryLock() {
		return
	}
	go func() {
		defer k.fetching.Unlock()
		// Asked again with the lock held: another fetch may have finished
		// between the check above and taking it.
		if !k.dueStale() {
			return
		}
		if err := k.fetchNow(context.Background()); err != nil && k.log != nil {
			k.log.Warn("mcp: cannot refresh the issuer's signing keys; the cached ones stay in use",
				"jwks_url", k.url, "retry_in", keysRefreshMin, "err", err)
		}
	}()
}

// dueStale reports whether the keys are past keysMaxAge and no fetch has been
// tried within keysRefreshMin.
func (k *accessKeys) dueStale() bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return !k.good.IsZero() && time.Since(k.good) > keysMaxAge &&
		time.Since(k.fetched) >= keysRefreshMin
}

// refresh fetches the keys unless that was tried within keysRefreshMin, in
// which case it answers with how that attempt went. One fetch at a time: the
// others wait for it, and then find it recent.
func (k *accessKeys) refresh(ctx context.Context) error {
	k.fetching.Lock()
	defer k.fetching.Unlock()

	k.mu.RLock()
	recent := !k.fetched.IsZero() && time.Since(k.fetched) < keysRefreshMin
	lastErr := k.lastErr
	k.mu.RUnlock()
	if recent {
		return lastErr
	}
	return k.fetchNow(ctx)
}

// fetchNow fetches and stores the result. Called with fetching held.
//
// Detached from the caller's cancellation: the answer is shared by every
// request until the next fetch, so one caller hanging up must not leave the
// rest with "context canceled" for keysRefreshMin. The HTTP client's timeout
// still bounds it.
func (k *accessKeys) fetchNow(ctx context.Context) error {
	keys, err := k.fetch(context.WithoutCancel(ctx))

	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	k.fetched, k.lastErr = now, err
	if err == nil {
		k.keys, k.good = keys, now
	}
	return err
}

func (k *accessKeys) fetch(ctx context.Context) ([]jose.JSONWebKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching keys: %w", err)
	}
	res, err := k.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching keys: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching keys: %s answered %s", k.url, res.Status)
	}
	var set jose.JSONWebKeySet
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&set); err != nil {
		return nil, fmt.Errorf("fetching keys: %s: %w", k.url, err)
	}
	return set.Keys, nil
}
