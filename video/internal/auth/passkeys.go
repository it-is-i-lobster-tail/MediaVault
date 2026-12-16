package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth/authdb"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey"
)

// Passkey limits.
const (
	// MaxPasskeys is the most passkeys one account may hold.
	MaxPasskeys = 20
	// maxLiveCeremonies bounds each kind of ceremony: sign-in starts are
	// public, so without a cap a flood of them would grow the table until
	// the sweep, and a flood of sign-in starts must not stop registration
	// (or the reverse). Sign-in ceremonies are also capped per network
	// (maxLivePerRequester), registrations per user.
	maxLiveCeremonies = 10000
	// maxLiveRegistrations bounds one user's registration ceremonies: as
	// many as the passkeys an account may hold.
	maxLiveRegistrations = MaxPasskeys
	maxPasskeyName       = 64
)

// Ceremony kinds.
const (
	ceremonyRegister = "register"
	ceremonyLogin    = "login"
)

// Passkey is a stored passkey as its owner sees it. Times are unix ms;
// LastUsedAt is 0 until the first sign-in with it.
type Passkey struct {
	ID             string
	Name           string
	CreatedAt      int64
	LastUsedAt     int64
	UserVerified   bool
	BackupEligible bool
	BackupState    bool
	Transports     []string
}

// PasskeysEnabled reports whether a relying party is configured.
func (s *Service) PasskeysEnabled() bool { return s.cfg.Passkeys != nil }

func toPasskey(p authdb.Passkey) Passkey {
	out := Passkey{
		ID: p.ID, Name: p.Name, CreatedAt: p.CreatedAt, LastUsedAt: p.LastUsedAt.Int64,
		UserVerified: p.UserVerified != 0, BackupEligible: p.BackupEligible != 0, BackupState: p.BackupState != 0,
		Transports: []string{},
	}
	if p.Transports != "" {
		out.Transports = strings.Split(p.Transports, ",")
	}
	return out
}

func toCredential(p authdb.Passkey) passkey.Credential {
	c := passkey.Credential{
		ID: p.CredentialID, PublicKey: p.PublicKey, AAGUID: p.Aaguid, SignCount: uint32(p.SignCount),
		AttestationFormat: p.AttestationFormat,
		UserVerified:      p.UserVerified != 0, BackupEligible: p.BackupEligible != 0, BackupState: p.BackupState != 0,
	}
	if p.Transports != "" {
		c.Transports = strings.Split(p.Transports, ",")
	}
	return c
}

// rpUser builds the relying party's view of a user: the handle is the
// user id, the name the email when set (what account pickers show), else
// the display name.
func rpUser(u authdb.User, creds []authdb.Passkey) passkey.User {
	name := u.DisplayName
	if u.Email.Valid {
		name = u.Email.String
	}
	out := passkey.User{Handle: []byte(u.ID), Name: name, DisplayName: u.DisplayName}
	for _, c := range creds {
		out.Credentials = append(out.Credentials, toCredential(c))
	}
	return out
}

func cleanPasskeyName(n string) (string, error) {
	n = strings.TrimSpace(n)
	if n == "" {
		return "Passkey", nil
	}
	if len(n) > maxPasskeyName || !plainText(n) {
		return "", fmt.Errorf("%w: passkey name must be at most %d bytes of text without control or format characters", ErrInvalid, maxPasskeyName)
	}
	return n, nil
}

// newCeremony stores a ceremony's state and returns its id. requester is
// the starting client's network (requesterOf).
func (s *Service) newCeremony(ctx context.Context, kind string, userID sql.NullString, state []byte, requester string) (string, error) {
	id := db.NewID()
	now := s.nowMS()
	full := &RateLimitedError{RetryAfter: passkey.CeremonyTTL}
	err := s.tx(ctx, func(q *authdb.Queries) error {
		if err := q.PurgeExpiredCeremonies(ctx, now); err != nil {
			return err
		}
		if kind == ceremonyRegister {
			n, err := q.CountLiveCeremoniesOf(ctx, authdb.CountLiveCeremoniesOfParams{UserID: userID, ExpiresAt: now})
			if err != nil {
				return err
			}
			if n >= maxLiveRegistrations {
				return full
			}
		} else {
			n, err := q.CountLiveCeremoniesFrom(ctx, authdb.CountLiveCeremoniesFromParams{Requester: requester, ExpiresAt: now})
			if err != nil {
				return err
			}
			if n >= maxLivePerRequester {
				return full
			}
		}
		n, err := q.CountLiveCeremonies(ctx, authdb.CountLiveCeremoniesParams{Kind: kind, ExpiresAt: now})
		if err != nil {
			return err
		}
		if n >= maxLiveCeremonies {
			return full
		}
		return q.InsertCeremony(ctx, authdb.InsertCeremonyParams{
			ID: id, Kind: kind, UserID: userID, State: state, Requester: requester,
			CreatedAt: now, ExpiresAt: now + passkey.CeremonyTTL.Milliseconds(),
		})
	})
	if err != nil {
		var rl *RateLimitedError
		if errors.As(err, &rl) {
			return "", err
		}
		return "", fmt.Errorf("auth: store passkey ceremony: %w", err)
	}
	return id, nil
}

// takeCeremony deletes and returns a live ceremony of kind (and, for a
// registration, of userID). Anything else is ErrPasskeyFailed; the row is
// gone either way, so a ceremony is tried once.
func (s *Service) takeCeremony(ctx context.Context, id, kind, userID string) (authdb.PasskeyCeremony, error) {
	if len(id) > 64 || id == "" {
		return authdb.PasskeyCeremony{}, ErrPasskeyFailed
	}
	var c authdb.PasskeyCeremony
	err := s.tx(ctx, func(q *authdb.Queries) (err error) {
		c, err = q.TakeCeremony(ctx, id)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrPasskeyFailed
	}
	if err != nil {
		return c, fmt.Errorf("auth: take passkey ceremony: %w", err)
	}
	if c.ExpiresAt <= s.nowMS() || c.Kind != kind || c.UserID.String != userID {
		return c, ErrPasskeyFailed
	}
	return c, nil
}

// PasskeyRegisterStart begins registering a passkey for the caller and
// returns the ceremony id and the options for the authenticator.
func (s *Service) PasskeyRegisterStart(ctx context.Context, p Principal) (string, passkey.CreationOptions, error) {
	if s.cfg.Passkeys == nil {
		return "", passkey.CreationOptions{}, ErrPasskeysDisabled
	}
	if p.SignInMethod == SignInPairing {
		return "", passkey.CreationOptions{}, ErrPairedRegistrar
	}
	u, err := s.q.GetUser(ctx, p.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", passkey.CreationOptions{}, ErrUnauthenticated
	}
	if err != nil {
		return "", passkey.CreationOptions{}, fmt.Errorf("auth: passkey register: %w", err)
	}
	creds, err := s.q.ListUserPasskeys(ctx, p.UserID)
	if err != nil {
		return "", passkey.CreationOptions{}, fmt.Errorf("auth: passkey register: %w", err)
	}
	if len(creds) >= MaxPasskeys {
		return "", passkey.CreationOptions{}, ErrPasskeyLimit
	}
	opts, state, err := s.cfg.Passkeys.BeginRegistration(rpUser(u, creds))
	if err != nil {
		return "", passkey.CreationOptions{}, err
	}
	id, err := s.newCeremony(ctx, ceremonyRegister, sql.NullString{String: p.UserID, Valid: true}, state, "")
	if err != nil {
		return "", passkey.CreationOptions{}, err
	}
	return id, opts, nil
}

// PasskeyRegisterFinish verifies the authenticator's answer to the
// caller's registration ceremony and stores the passkey under name ("" for
// a default). A ceremony that is not the caller's, used, expired, or a
// response that does not verify is ErrPasskeyFailed.
func (s *Service) PasskeyRegisterFinish(ctx context.Context, p Principal, ceremonyID, name string, r passkey.RegistrationResponse) (Passkey, error) {
	if s.cfg.Passkeys == nil {
		return Passkey{}, ErrPasskeysDisabled
	}
	if p.SignInMethod == SignInPairing {
		return Passkey{}, ErrPairedRegistrar
	}
	name, err := cleanPasskeyName(name)
	if err != nil {
		return Passkey{}, err
	}
	c, err := s.takeCeremony(ctx, ceremonyID, ceremonyRegister, p.UserID)
	if err != nil {
		return Passkey{}, err
	}
	u, err := s.q.GetUser(ctx, p.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		return Passkey{}, ErrUnauthenticated
	}
	if err != nil {
		return Passkey{}, fmt.Errorf("auth: passkey register: %w", err)
	}
	creds, err := s.q.ListUserPasskeys(ctx, p.UserID)
	if err != nil {
		return Passkey{}, fmt.Errorf("auth: passkey register: %w", err)
	}
	cred, err := s.cfg.Passkeys.FinishRegistration(rpUser(u, creds), c.State, r)
	if err != nil {
		s.log.WarnContext(ctx, "auth: passkey registration refused", "user_id", p.UserID, "err", err)
		return Passkey{}, ErrPasskeyFailed
	}
	id := db.NewID()
	err = s.tx(ctx, func(q *authdb.Queries) error {
		n, err := q.CountUserPasskeys(ctx, p.UserID)
		if err != nil {
			return err
		}
		if n >= MaxPasskeys {
			return ErrPasskeyLimit
		}
		err = q.InsertPasskey(ctx, authdb.InsertPasskeyParams{
			ID: id, UserID: p.UserID, CredentialID: cred.ID, PublicKey: cred.PublicKey, Name: name,
			Aaguid: cred.AAGUID, SignCount: int64(cred.SignCount), Transports: strings.Join(cred.Transports, ","),
			AttestationFormat: cred.AttestationFormat, UserVerified: b2i(cred.UserVerified),
			BackupEligible: b2i(cred.BackupEligible), BackupState: b2i(cred.BackupState), CreatedAt: s.nowMS(),
		})
		if db.IsUniqueViolation(err) {
			// The credential is registered already (to this account or,
			// were the authenticator to reuse an id, another).
			return ErrPasskeyFailed
		}
		return err
	})
	if err != nil {
		if errors.Is(err, ErrPasskeyLimit) || errors.Is(err, ErrPasskeyFailed) {
			return Passkey{}, err
		}
		return Passkey{}, fmt.Errorf("auth: store passkey: %w", err)
	}
	row, err := s.q.GetPasskey(ctx, id)
	if err != nil {
		return Passkey{}, fmt.Errorf("auth: read passkey: %w", err)
	}
	s.log.InfoContext(ctx, "auth: passkey registered", "user_id", p.UserID, "passkey_id", id)
	return toPasskey(row), nil
}

// ListPasskeys returns a user's passkeys, oldest first.
func (s *Service) ListPasskeys(ctx context.Context, userID string) ([]Passkey, error) {
	rows, err := s.q.ListUserPasskeys(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("auth: list passkeys: %w", err)
	}
	out := make([]Passkey, len(rows))
	for i, r := range rows {
		out[i] = toPasskey(r)
	}
	return out, nil
}

// RenamePasskey renames one of the user's passkeys; anyone else's is
// ErrNotFound.
func (s *Service) RenamePasskey(ctx context.Context, userID, id, name string) (Passkey, error) {
	name, err := cleanPasskeyName(name)
	if err != nil {
		return Passkey{}, err
	}
	var n int64
	if err := s.tx(ctx, func(q *authdb.Queries) (err error) {
		n, err = q.RenamePasskey(ctx, authdb.RenamePasskeyParams{Name: name, ID: id, UserID: userID})
		return err
	}); err != nil {
		return Passkey{}, fmt.Errorf("auth: rename passkey: %w", err)
	}
	if n == 0 {
		return Passkey{}, ErrNotFound
	}
	row, err := s.q.GetPasskey(ctx, id)
	if err != nil {
		return Passkey{}, fmt.Errorf("auth: read passkey: %w", err)
	}
	return toPasskey(row), nil
}

// DeletePasskey removes one of the user's passkeys; anyone else's is
// ErrNotFound. Sessions it started stay: they are sessions of the account.
func (s *Service) DeletePasskey(ctx context.Context, userID, id string) error {
	var n int64
	if err := s.tx(ctx, func(q *authdb.Queries) (err error) {
		n, err = q.DeletePasskey(ctx, authdb.DeletePasskeyParams{ID: id, UserID: userID})
		return err
	}); err != nil {
		return fmt.Errorf("auth: delete passkey: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// PasskeySignInStart begins a usernameless sign-in for the client at ip.
// Too many live ceremonies (from the client's network, or all together)
// is a *RateLimitedError.
func (s *Service) PasskeySignInStart(ctx context.Context, ip string) (string, passkey.RequestOptions, error) {
	if s.cfg.Passkeys == nil {
		return "", passkey.RequestOptions{}, ErrPasskeysDisabled
	}
	opts, state, err := s.cfg.Passkeys.BeginLogin()
	if err != nil {
		return "", passkey.RequestOptions{}, err
	}
	id, err := s.newCeremony(ctx, ceremonyLogin, sql.NullString{}, state, requesterOf(ip))
	if err != nil {
		return "", passkey.RequestOptions{}, err
	}
	return id, opts, nil
}

// PasskeySignInFinish verifies a sign-in and starts a session on the
// device for the credential's owner. Every failure is ErrPasskeyFailed: an
// unknown, used, expired or registration ceremony, a response that does
// not verify (challenge, origin, relying party, signature), a credential
// that is unknown or not the user handle's, a disabled account, a counter
// that did not increase (also logged: a possible cloned authenticator).
func (s *Service) PasskeySignInFinish(ctx context.Context, ceremonyID string, r passkey.AssertionResponse, d DeviceParams, ip string) (TokenSet, error) {
	if s.cfg.Passkeys == nil {
		return TokenSet{}, ErrPasskeysDisabled
	}
	if err := d.clean(); err != nil {
		return TokenSet{}, err
	}
	c, err := s.takeCeremony(ctx, ceremonyID, ceremonyLogin, "")
	if err != nil {
		return TokenSet{}, err
	}
	var row authdb.Passkey
	lookup := func(credID, handle []byte) (passkey.User, error) {
		p, err := s.q.GetPasskeyByCredentialID(ctx, credID)
		if err != nil {
			return passkey.User{}, fmt.Errorf("credential lookup: %w", err)
		}
		if p.UserID != string(handle) {
			return passkey.User{}, errors.New("credential is not the user handle's")
		}
		u, err := s.q.GetUser(ctx, p.UserID)
		if err != nil {
			return passkey.User{}, fmt.Errorf("user lookup: %w", err)
		}
		if u.Disabled != 0 {
			return passkey.User{}, errors.New("user disabled")
		}
		row = p
		return rpUser(u, []authdb.Passkey{p}), nil
	}
	_, cred, err := s.cfg.Passkeys.FinishLogin(c.State, r, lookup)
	if errors.Is(err, passkey.ErrCounterRegressed) {
		s.log.WarnContext(ctx, "auth: passkey sign-in refused: the signature counter went back (cloned authenticator?)",
			"user_id", row.UserID, "passkey_id", row.ID, "stored", row.SignCount, "presented", cred.SignCount)
		return TokenSet{}, ErrPasskeyFailed
	}
	if err != nil {
		s.log.InfoContext(ctx, "auth: passkey sign-in refused", "err", err)
		return TokenSet{}, ErrPasskeyFailed
	}
	var (
		ok       bool
		ts       TokenSet
		replaced []ended
		after    []func()
	)
	err = s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		ok = false
		n, err := q.UsePasskey(ctx, authdb.UsePasskeyParams{
			SignCount: int64(cred.SignCount), UserVerified: b2i(cred.UserVerified), BackupState: b2i(cred.BackupState),
			LastUsedAt: sql.NullInt64{Int64: s.nowMS(), Valid: true}, ID: row.ID, OldSignCount: row.SignCount,
		})
		if err != nil || n == 0 {
			return err // deleted meanwhile, or another sign-in moved the counter
		}
		u, err := q.GetUser(ctx, row.UserID)
		if err != nil || u.Disabled != 0 {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if ts, replaced, after, err = s.startSession(ctx, q, tx, u.ID, d, ip, SignInPasskey); err != nil {
			return err
		}
		ok = true
		return nil
	})
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: passkey sign-in: %w", err)
	}
	if !ok {
		return TokenSet{}, ErrPasskeyFailed
	}
	s.finish(after, replaced...)
	return ts, nil
}
