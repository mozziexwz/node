package control

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// authIndex is the immutable part of the state that every authenticated API
// request needs: the whole-site backup gate, sessions and their users. It is
// built from one database read that returns the payload together with its
// revision, and reused until control_state.revision changes. The revision is
// read on every request, so a gate, a revoked session or a suspended account
// written by another process is seen on the next request.
//
// Ordinary Store.View/Update calls keep decoding their own private copy: a
// recovery preview may modify its snapshot, which must never leak here.
type authIndex struct {
	revision int64
	gate     bool
	sessions map[string]Session
	users    map[string]User
}

type authCache struct {
	mu    sync.Mutex
	index atomic.Pointer[authIndex]
}

func (a *App) authSnapshot() (*authIndex, error) {
	revision, err := a.Store.Revision()
	if err != nil {
		return nil, err
	}
	if index := a.auth.index.Load(); index != nil && index.revision == revision {
		return index, nil
	}
	a.auth.mu.Lock()
	defer a.auth.mu.Unlock()
	if index := a.auth.index.Load(); index != nil && index.revision == revision {
		return index, nil
	}
	state, revision, err := a.Store.Snapshot()
	if err != nil {
		return nil, err
	}
	index := &authIndex{revision: revision, gate: backupPauseGatePresent(state), sessions: make(map[string]Session, len(state.Sessions)), users: make(map[string]User, len(state.Users))}
	for hash, session := range state.Sessions {
		if session != nil {
			index.sessions[hash] = *session
		}
	}
	for id, user := range state.Users {
		if user != nil {
			index.users[id] = *user
		}
	}
	a.auth.index.Store(index)
	return index, nil
}

// identityFrom resolves a session hash against the index. The session
// lifetime is checked against the current time on every request; callers
// receive copies and never share the index's values.
func (index *authIndex) identityFrom(hash string) (*requestIdentity, error) {
	session, ok := index.sessions[hash]
	if !ok || session.ExpiresAt <= time.Now().UnixMilli() {
		return nil, errors.New("会话已失效，请重新登录")
	}
	user, ok := index.users[session.UserID]
	if !ok || user.Status != "active" {
		return nil, errors.New("账号已停用或不存在")
	}
	return &requestIdentity{user: &user, session: &session, hash: hash}, nil
}
