package auth

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// fakeStore is an in-memory Store used by the service and HTTP tests.
type fakeStore struct {
	mu       sync.Mutex
	users    map[string]User // by email
	byID     map[string]User
	sessions map[string]RefreshToken // by hash
	attempts []attempt
	resets   map[string]resetRow // by token hash
	seq      int
	failNext error
}

// resetRow mirrors password_reset_tokens closely enough to exercise single use.
type resetRow struct {
	userID    string
	expiresAt time.Time
	usedAt    *time.Time
}

type attempt struct {
	email  string
	ip     string
	action string
	ok     bool
	at     time.Time
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		users:    map[string]User{},
		byID:     map[string]User{},
		sessions: map[string]RefreshToken{},
		resets:   map[string]resetRow{},
	}
}

func (f *fakeStore) CreateUser(_ context.Context, email, hash, name string) (User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext != nil {
		err := f.failNext
		f.failNext = nil
		return User{}, err
	}
	if _, ok := f.users[email]; ok {
		return User{}, ErrEmailTaken
	}
	f.seq++
	u := User{ID: fmt.Sprintf("11111111-1111-1111-1111-%012d", f.seq), Email: email,
		PasswordHash: hash, FullName: name, Role: "user", IsActive: true}
	f.users[email] = u
	f.byID[u.ID] = u
	return u, nil
}

func (f *fakeStore) UserByEmail(_ context.Context, email string) (User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[email]
	if !ok {
		return User{}, ErrInvalidCredentials
	}
	return u, nil
}

func (f *fakeStore) UserByID(_ context.Context, id string) (User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return User{}, ErrInvalidCredentials
	}
	return u, nil
}

func (f *fakeStore) UpdatePasswordHash(_ context.Context, id, hash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.byID[id]
	u.PasswordHash = hash
	f.byID[id] = u
	f.users[u.Email] = u
	return nil
}

func (f *fakeStore) MarkLogin(context.Context, string) error { return nil }

func (f *fakeStore) StoreRefreshToken(_ context.Context, userID, hash string, exp time.Time, _, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("22222222-2222-2222-2222-%012d", f.seq)
	f.sessions[hash] = RefreshToken{ID: id, UserID: userID, TokenHash: hash, ExpiresAt: exp}
	return id, nil
}

func (f *fakeStore) RefreshTokenByHash(_ context.Context, hash string) (RefreshToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rt, ok := f.sessions[hash]
	if !ok {
		return RefreshToken{}, ErrTokenInvalid
	}
	return rt, nil
}

func (f *fakeStore) RevokeRefreshToken(_ context.Context, id string, replacedBy *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for h, rt := range f.sessions {
		if rt.ID == id {
			if rt.RevokedAt == nil {
				now := time.Now()
				rt.RevokedAt = &now
			}
			f.sessions[h] = rt
		}
	}
	return nil
}

func (f *fakeStore) RevokeAllForUser(_ context.Context, userID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	for h, rt := range f.sessions {
		if rt.UserID == userID && rt.RevokedAt == nil {
			rt.RevokedAt = &now
			f.sessions[h] = rt
		}
	}
	return nil
}

func (f *fakeStore) RecordAttempt(_ context.Context, email, ip, action string, ok bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = append(f.attempts, attempt{email, ip, action, ok, time.Now()})
	return nil
}

func (f *fakeStore) RecentFailures(_ context.Context, email, ip string, since time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, a := range f.attempts {
		if a.action == "login" && !a.ok && a.at.After(since) && (a.email == email || (ip != "" && a.ip == ip)) {
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) revokeCount(userID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, rt := range f.sessions {
		if rt.UserID == userID && rt.RevokedAt != nil {
			n++
		}
	}
	return n
}

func (f *fakeStore) CreatePasswordResetToken(_ context.Context, userID, tokenHash string, expiresAt time.Time, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets[tokenHash] = resetRow{userID: userID, expiresAt: expiresAt}
	return nil
}

func (f *fakeStore) ConsumePasswordResetToken(_ context.Context, tokenHash string, now time.Time) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.resets[tokenHash]
	if !ok || row.usedAt != nil || !row.expiresAt.After(now) {
		return "", ErrBadResetToken
	}
	used := now
	row.usedAt = &used
	f.resets[tokenHash] = row
	return row.userID, nil
}

func (f *fakeStore) InvalidatePasswordResetTokens(_ context.Context, userID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for hash, row := range f.resets {
		if row.userID == userID && row.usedAt == nil {
			used := time.Now()
			row.usedAt = &used
			f.resets[hash] = row
		}
	}
	return nil
}
