package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

/* accessKeys is the key set the MCP endpoint's access tokens are checked
 * against: the issuer's JWKS, fetched when a token names a key it has not seen.
 *
 * It exists instead of go-oidc's RemoteKeySet for one reason. RemoteKeySet
 * fetches the JWKS again whenever a signature fails to verify against what it
 * holds — the right thing for a login, where every token comes from the IdP,
 * and the wrong thing for an endpoint anyone can POST to: each forged token
 * would cost a request to the IdP, and an IdP that throttles them would turn
 * forgeries into 503s and idp_unavailable, the one result that means an
 * outage. So:
 *
 *   - A token whose key id is known, and whose signature does not verify with
 *     that key, is simply refused. No fetch: the keys are not the problem.
 *
 *   - A token naming a key id not yet seen — the IdP rotated its keys, or this
 *     is the first token — fetches the JWKS, at most once per keysRefreshMin.
 *     Within that interval a refused fetch is answered from memory rather than
 *     asked again, so an IdP that is down is not hammered either.
 */
type accessKeys struct {
	url string
	hc  *http.Client

	mu      sync.Mutex
	keys    []jose.JSONWebKey
	fetched time.Time // last attempt, successful or not
	lastErr error     // of that attempt
}

// keysRefreshMin is how often an unknown key id may send vlui to the IdP.
const keysRefreshMin = 30 * time.Second

func newAccessKeys(url string, hc *http.Client) *accessKeys {
	return &accessKeys{url: url, hc: hc}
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

	keys, known := k.lookup(kid)
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}
	if known {
		return nil, errors.New("signature does not verify with the issuer's key")
	}

	if err := k.refresh(ctx); err != nil {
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
	k.mu.Lock()
	defer k.mu.Unlock()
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

// refresh fetches the JWKS unless that was tried within keysRefreshMin. It is
// serialised by the lock, so a burst of tokens with a new key id costs one
// fetch.
func (k *accessKeys) refresh(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.fetched.IsZero() && time.Since(k.fetched) < keysRefreshMin {
		return k.lastErr
	}
	keys, err := k.fetch(ctx)
	k.fetched, k.lastErr = time.Now(), err
	if err == nil {
		k.keys = keys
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
