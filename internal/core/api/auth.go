package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

type Verifier interface {
	Required() bool
	VerifyLogin(username, password string) bool
	VerifyToken(token string) bool
}

type StaticVerifier struct {
	Disabled bool
	Username string
	Password string
	Token    string
}

func (v StaticVerifier) Required() bool { return !v.Disabled }

func (v StaticVerifier) VerifyLogin(username, password string) bool {
	user := sameSecret(v.Username, username)
	pass := sameSecret(v.Password, password)
	return user && pass
}

func (v StaticVerifier) VerifyToken(token string) bool { return sameSecret(v.Token, token) }

func sameSecret(want, got string) bool {
	a, b := sha256.Sum256([]byte(want)), sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1 && want != ""
}

type Gate struct {
	verifier  Verifier
	profiles  profile.Registry
	lookupEnv func(string) string
}

type Grant struct {
	Allowed bool
	Global  bool
	Scope   []string
}

func NewGate(verifier Verifier, profiles profile.Registry, lookupEnv func(string) string) (Gate, error) {
	if verifier == nil || lookupEnv == nil {
		return Gate{}, errors.New("gate: a verifier and an environment lookup are required")
	}
	return Gate{verifier: verifier, profiles: profiles, lookupEnv: lookupEnv}, nil
}

func (g Gate) Required() bool { return g.verifier == nil || g.verifier.Required() }

func (g Gate) Token(token string) bool { return g.verifier != nil && g.verifier.VerifyToken(token) }

func (g Gate) Check(category, username, password string) Grant {
	if g.verifier == nil {
		return Grant{}
	}
	if g.verifier.VerifyLogin(username, password) || g.verifier.VerifyToken(password) {
		return Grant{Allowed: true, Global: true}
	}
	owned := g.arrCategories(username, password)
	allowed := len(owned) > 0 && (category == "" || slices.ContainsFunc(owned, func(c string) bool {
		return strings.EqualFold(c, category)
	}))
	return Grant{Allowed: allowed || !g.verifier.Required(), Scope: owned}
}

func (g Gate) arrCategories(host, key string) []string {
	var owned []string
	for _, p := range g.profiles.Profiles() {
		if p.Arr == nil {
			continue
		}
		matched := sameSecret(strings.TrimSpace(g.lookupEnv(p.Arr.APIKeyEnv)), key)
		if matched && (host == "" || host == p.Arr.Host) {
			owned = append(owned, p.Category)
		}
	}
	return owned
}

const defaultSessionTTL = 24 * time.Hour

type Sessions struct {
	aead cipher.AEAD
	ttl  time.Duration
	now  func() time.Time
}

type session struct {
	User      string `json:"u"`
	Proof     string `json:"k"`
	ExpiresAt int64  `json:"e"`
}

func NewSessions(secret []byte, ttl time.Duration, now func() time.Time) (Sessions, error) {
	if len(secret) == 0 {
		secret = []byte(rand.Text())
	}
	if ttl < time.Second {
		ttl = defaultSessionTTL
	}
	if now == nil {
		now = time.Now
	}
	key := sha256.Sum256(secret)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return Sessions{}, fmt.Errorf("sessions: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return Sessions{}, fmt.Errorf("sessions: %w", err)
	}
	return Sessions{aead: aead, ttl: ttl, now: now}, nil
}

func (s Sessions) Ready() bool { return s.aead != nil }

func (s Sessions) TTL() time.Duration { return s.ttl }

func (s Sessions) Seal(username, password string) (string, error) {
	plain, err := json.Marshal(session{User: username, Proof: password, ExpiresAt: s.now().Add(s.ttl).UnixNano()})
	if err != nil {
		return "", fmt.Errorf("seal the session: %w", err)
	}
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, plain, nil)), nil
}

func (s Sessions) Open(token string) (string, string, bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || s.aead == nil || len(sealed) < s.aead.NonceSize() {
		return "", "", false
	}
	nonce, box := sealed[:s.aead.NonceSize()], sealed[s.aead.NonceSize():]
	plain, err := s.aead.Open(nil, nonce, box, nil)
	if err != nil {
		return "", "", false
	}
	var held session
	if json.Unmarshal(plain, &held) != nil || s.now().UnixNano() >= held.ExpiresAt {
		return "", "", false
	}
	return held.User, held.Proof, true
}
