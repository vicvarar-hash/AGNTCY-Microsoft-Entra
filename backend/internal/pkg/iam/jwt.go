// Copyright 2025 AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package iam

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jws"
	"github.com/lestrrat-go/jwx/v3/jwt"
)

type Claims map[string]interface{}

type JwtVerifier interface {
	VerifyAccessToken(tokenString string) (Claims, error)
}

type genericJwtVerifier struct {
	issuer           string
	userCid          string
	userCidClaimName string
	audience         string
	jwksURI          string

	mu        sync.RWMutex
	cachedSet jwk.Set
	fetchedAt time.Time
}

func getJwksURI(issuer string) (string, error) {
	discoveryURL := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	resp, err := http.Get(discoveryURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("discovery endpoint returned %d", resp.StatusCode)
	}

	var config struct {
		JwksURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&config); err != nil {
		return "", err
	}

	if config.JwksURI == "" {
		return "", fmt.Errorf("jwks_uri not found")
	}

	return config.JwksURI, nil
}

func NewJwtVerifier(issuer, userCid, userCidClaimName, audience string) JwtVerifier {
	jwksURI, err := getJwksURI(issuer)
	if err != nil {
		if strings.Contains(issuer, "microsoftonline.com") {
			// standard Entra ID v2 JWKS
			jwksURI = strings.TrimRight(issuer, "/") + "/discovery/v2.0/keys"
		} else {
			// Okta default fallback
			jwksURI = strings.TrimRight(issuer, "/") + "/v1/keys"
		}
		log.Printf("OIDC discovery failed, using fallback JWKS URI: %s", jwksURI)
	} else {
		log.Printf("Found JWKS URI from discovery: %s", jwksURI)
	}

	verifier := &genericJwtVerifier{
		issuer:           issuer,
		userCid:          userCid,
		userCidClaimName: userCidClaimName,
		audience:         audience,
		jwksURI:          jwksURI,
	}

	verifier.refreshKeys(context.Background())
	return verifier
}

func (v *genericJwtVerifier) refreshKeys(ctx context.Context) (jwk.Set, error) {
	v.mu.RLock()
	if v.cachedSet != nil && time.Since(v.fetchedAt) < 15*time.Minute {
		set := v.cachedSet
		v.mu.RUnlock()
		return set, nil
	}
	v.mu.RUnlock()

	v.mu.Lock()
	defer v.mu.Unlock()

	// double check
	if v.cachedSet != nil && time.Since(v.fetchedAt) < 15*time.Minute {
		return v.cachedSet, nil
	}

	set, err := jwk.Fetch(ctx, v.jwksURI)
	if err != nil {
		log.Printf("Failed to fetch keys from %s: %v", v.jwksURI, err)
		if v.cachedSet != nil {
			return v.cachedSet, nil
		}
		return nil, err
	}

	v.cachedSet = set
	v.fetchedAt = time.Now()
	return set, nil
}

// verifySignatureWithRawKeys tries to verify the JWS token by exporting each JWK as a
// raw RSA public key and calling jws.WithKey directly. This bypasses lestrrat-go/jwx v3's
// strict requirement that JWK entries have an explicit `alg` field — which Entra ID omits.
func verifySignatureWithRawKeys(tokenString string, keyset jwk.Set) ([]byte, error) {
	for i := 0; i < keyset.Len(); i++ {
		key, _ := keyset.Key(i)
		var rawKey rsa.PublicKey
		if err := jwk.Export(key, &rawKey); err != nil {
			continue
		}
		payload, err := jws.Verify([]byte(tokenString), jws.WithKey(jwa.RS256(), &rawKey))
		if err == nil {
			return payload, nil
		}
	}
	return nil, fmt.Errorf("could not verify token signature with any key in the JWKS")
}

func (v *genericJwtVerifier) VerifyAccessToken(tokenString string) (Claims, error) {
	ctx := context.Background()

	keyset, err := v.refreshKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get jwks keyset: %w", err)
	}

	// Verify signature by exporting raw RSA keys from the JWKS and using jws.WithKey.
	// This is necessary because Entra ID omits the `alg` field in their JWK entries,
	// which causes jws.WithKeySet to fail in lestrrat-go/jwx v3.
	payload, err := verifySignatureWithRawKeys(tokenString, keyset)
	if err != nil {
		return nil, fmt.Errorf("failed to verify access token signature: %w", err)
	}

	// Parse the verified payload into a JWT (signature already verified above)
	parsedToken, err := jwt.Parse(
		payload,
		jwt.WithVerify(false),
		jwt.WithValidate(true),
		jwt.WithIssuer(v.issuer),
		jwt.WithAcceptableSkew(5*time.Minute),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to parse access token claims: %w", err)
	}

	jsonData, err := json.Marshal(parsedToken)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal token: %w", err)
	}

	var claimsMap map[string]interface{}
	if err := json.Unmarshal(jsonData, &claimsMap); err != nil {
		return nil, fmt.Errorf("failed to extract token claims: %w", err)
	}

	if v.audience != "" {
		auds, ok := claimsMap["aud"]
		if !ok {
			return nil, fmt.Errorf("audience claim missing")
		}
		
		found := false
		switch a := auds.(type) {
		case string:
			if a == v.audience {
				found = true
			}
		case []interface{}:
			for _, aud := range a {
				if strAud, ok := aud.(string); ok && strAud == v.audience {
					found = true
					break
				}
			}
		}
		
		if !found {
			return nil, fmt.Errorf("audience mismatch: expected %s, got %v", v.audience, auds)
		}
	}

	if v.userCidClaimName != "" && v.userCid != "" {
		val, ok := claimsMap[v.userCidClaimName]
		if !ok {
			return nil, fmt.Errorf("claim %s not found", v.userCidClaimName)
		}

		matched := false
		switch vTyped := val.(type) {
		case string:
			if vTyped == v.userCid {
				matched = true
			}
		case []interface{}:
			for _, s := range vTyped {
				if str, ok := s.(string); ok && str == v.userCid {
					matched = true
					break
				}
			}
		}
		if !matched {
			return nil, fmt.Errorf("claim %s mismatch: expected %s, got %v", v.userCidClaimName, v.userCid, val)
		}
	}

	return Claims(claimsMap), nil
}
