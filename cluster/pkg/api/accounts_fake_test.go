package api_test

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// The fake store's half of RFC-0031: person invitations kept in memory,
// so the permission matrix can walk the tenant-plane routes. The account
// half answers "no account" — the fake harness trusts no issuer, so no
// account route gets past authentication there (the real-store oracles
// live in accounts_test.go).

var errFakeNoAccounts = errors.New("fake store: accounts are exercised against Postgres")

type fakePersonInvitation struct {
	postgres.PersonInvitation
	hash string
}

func (f *fakeIdentity) personInvitationsMap() map[string]fakePersonInvitation {
	if f.personInvites == nil {
		f.personInvites = map[string]fakePersonInvitation{}
	}

	return f.personInvites
}

func (f *fakeIdentity) AccountByMaterial(context.Context, string) (postgres.Identity, bool, error) {
	return postgres.Identity{}, false, nil
}

func (f *fakeIdentity) EnsureAccount(context.Context, string, []string, string) (postgres.Identity, bool, error) {
	return postgres.Identity{}, false, errFakeNoAccounts
}

func (f *fakeIdentity) SetAccountProfile(context.Context, string, postgres.AccountProfile) (bool, error) {
	return false, errFakeNoAccounts
}

func (f *fakeIdentity) AccountTenants(context.Context, string) ([]postgres.AccountTenant, error) {
	return []postgres.AccountTenant{}, nil
}

func (f *fakeIdentity) TenantsCreatedByAccount(context.Context, string) (int, error) { return 0, nil }

func (f *fakeIdentity) CreateAccountTenant(context.Context, string, string, string, int) (postgres.Tenant, error) {
	return postgres.Tenant{}, errFakeNoAccounts
}

func (f *fakeIdentity) LeaveAccountTenant(context.Context, string, string) error {
	return postgres.ErrNotMember
}

func (f *fakeIdentity) RedeemPersonInvitation(context.Context, string, string, string, bool) (postgres.AccountTenant, error) {
	return postgres.AccountTenant{}, postgres.ErrInvitationNotFound
}

func (f *fakeIdentity) CreatePersonInvitation(_ context.Context, tenantID, tokenHash, email string, isAdmin bool, uses int, expiresAt time.Time, _ *string) (postgres.PersonInvitation, error) {
	id := "00000000-0000-4000-8000-" + f.personInviteSeq()
	p := postgres.PersonInvitation{ID: id, TenantID: tenantID, Email: email, IsAdmin: isAdmin, UsesLeft: uses, UsesTotal: uses,
		CreatedAt: time.Now(), ExpiresAt: expiresAt}
	f.personInvitationsMap()[id] = fakePersonInvitation{PersonInvitation: p, hash: tokenHash}
	return p, nil
}

func (f *fakeIdentity) ListPersonInvitations(_ context.Context, tenantID string) ([]postgres.PersonInvitation, error) {
	out := []postgres.PersonInvitation{}
	for _, p := range f.personInvitationsMap() {
		if p.TenantID == tenantID {
			out = append(out, p.PersonInvitation)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

func (f *fakeIdentity) RevokePersonInvitation(_ context.Context, tenantID, id string) (bool, error) {
	p, ok := f.personInvitationsMap()[id]
	if !ok || p.TenantID != tenantID || p.RevokedAt != nil {
		return false, nil
	}

	now := time.Now()
	p.RevokedAt = &now
	f.personInvitationsMap()[id] = p
	return true, nil
}

func (f *fakeIdentity) RevokePersonInvitationsBy(context.Context, string, string) (int64, error) {
	return 0, nil
}

// personInviteSeq answers a 12-digit sequence for fake invitation ids.
func (f *fakeIdentity) personInviteSeq() string {
	f.personInviteN++
	s := "000000000000" + strconv.Itoa(f.personInviteN)
	return s[len(s)-12:]
}

func (f *fakeIdentity) RedeemPersonInvitationAsNewAccount(context.Context, string, postgres.NewAccount, string, bool) (postgres.Identity, postgres.AccountTenant, error) {
	return postgres.Identity{}, postgres.AccountTenant{}, postgres.ErrInvitationNotFound
}
