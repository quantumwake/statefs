package cluster

import (
	"errors"
	"testing"
)

// TestTeamManagePolicyConformance is the rule 9 table. AdminOnly and
// the fake both run it. A later adapter joins the same table.
func TestTeamManagePolicyConformance(t *testing.T) {
	policies := []TeamManagePolicy{AdminOnly{}, TeamPolicyFake{}}
	caller := TeamCaller{MembershipID: "seat-1"}
	admin := TeamCaller{Admin: true, Manage: true, MembershipID: "admin-1"}
	noManage := TeamCaller{Admin: true, MembershipID: "admin-2"}
	operator := TeamCaller{Operator: true, MembershipID: "op"}
	app := TeamCaller{Application: true, MembershipID: "app"}
	member := TeamSubject{CallerIsMember: true}
	other := TeamSubject{Seat: "seat-2"}
	self := TeamSubject{Seat: "seat-1"}

	cases := []struct {
		name    string
		caller  TeamCaller
		subject TeamSubject
		action  string
		want    error
	}{
		{"operator creates", operator, TeamSubject{}, TeamCreate, nil},
		{"operator adds another seat", operator, other, TeamAddSeat, nil},
		{"operator cannot add itself", TeamCaller{Operator: true, MembershipID: "op"}, TeamSubject{Seat: "op"}, TeamAddSeat, ErrTeamSelfMembership},
		{"admin with manage renames", admin, TeamSubject{}, TeamRename, nil},
		{"admin with manage sets kinds", admin, TeamSubject{}, TeamSetGrantKinds, nil},
		{"admin with manage reads a team it is not in", admin, TeamSubject{}, TeamRead, nil},
		{"admin cannot remove itself", admin, TeamSubject{Seat: "admin-1"}, TeamRemoveSeat, ErrTeamSelfMembership},
		{"admin without manage is refused", noManage, TeamSubject{}, TeamDelete, ErrTeamManage},
		{"admin without manage reads its own team", noManage, member, TeamRead, nil},
		{"a seat reads its own team", caller, member, TeamRead, nil},
		{"a seat cannot read another team", caller, TeamSubject{}, TeamRead, ErrTeamRead},
		{"a seat cannot create", caller, TeamSubject{}, TeamCreate, ErrTeamManage},
		{"a seat cannot add another seat", caller, other, TeamAddSeat, ErrTeamManage},
		{"a seat cannot add itself", caller, self, TeamAddSeat, ErrTeamSelfMembership},
		{"an application is refused on read", app, member, TeamRead, ErrTeamApplication},
		{"an application admin is refused", TeamCaller{Application: true, Admin: true, Manage: true}, TeamSubject{}, TeamSetGrant, ErrTeamApplication},
		{"an unknown action is allowed for an administrator", admin, TeamSubject{}, "grant_self", nil},
		{"a seat is refused an unknown action", caller, member, "grant_self", ErrTeamManage},
		{"owner sets read on its namespace", TeamCaller{MembershipID: "own", Read: true, Own: true}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantRead}, TeamSetGrant, nil},
		{"owner sets write when it holds write", TeamCaller{MembershipID: "own", Read: true, Write: true, Own: true}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantWrite}, TeamSetGrant, nil},
		{"owner cannot set write without the cap", TeamCaller{MembershipID: "own", Read: true, Own: true}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantWrite}, TeamSetGrant, TeamGrantCapError{Access: GrantWrite}},
		{"owner without own cannot set read", TeamCaller{MembershipID: "own", Read: true, Write: true}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantRead}, TeamSetGrant, ErrTeamOwn},
		{"owner without own cannot set write", TeamCaller{MembershipID: "own", Read: true, Write: true}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantWrite}, TeamSetGrant, ErrTeamOwn},
		{"owner without own cannot delete", TeamCaller{MembershipID: "own", Read: true, Write: true}, TeamSubject{NamespaceOwner: true}, TeamSetGrant, ErrTeamOwn},
		{"owner deletes a team grant on its namespace", TeamCaller{MembershipID: "own", Own: true}, TeamSubject{NamespaceOwner: true}, TeamSetGrant, nil},
		{"owner cannot set kinds", TeamCaller{MembershipID: "own", Write: true}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantWrite}, TeamSetGrantKinds, ErrTeamManage},
		{"a seat cannot set a grant it does not own", caller, TeamSubject{GrantAccess: GrantRead}, TeamSetGrant, ErrTeamManage},
		{"an application that owns the namespace is refused", TeamCaller{Application: true, Read: true, Write: true, MembershipID: "app"}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantRead}, TeamSetGrant, ErrTeamApplication},
		{"an administrator without manage sets a grant it owns", TeamCaller{Admin: true, MembershipID: "admin-2", Read: true, Own: true}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantRead}, TeamSetGrant, nil},
		{"an administrator without manage and without own is refused", TeamCaller{Admin: true, MembershipID: "admin-2", Read: true, Write: true}, TeamSubject{NamespaceOwner: true, GrantAccess: GrantRead}, TeamSetGrant, ErrTeamOwn},
		{"a seat cannot add another seat by name", caller, TeamSubject{Username: "other"}, TeamAddSeat, ErrTeamManage},
		{"a seat cannot add itself by name", TeamCaller{MembershipID: "seat-1", Username: "seat"}, TeamSubject{Username: "seat"}, TeamAddSeat, ErrTeamSelfMembership},
	}

	for _, policy := range policies {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := policy.May(tc.caller, tc.subject, tc.action)
				if !errors.Is(err, tc.want) {
					t.Fatalf("May() = %v, want %v", err, tc.want)
				}
			})
		}
	}
}

// TestTeamManagePolicy is each action for the callers rule 9 names.
func TestTeamManagePolicy(t *testing.T) {
	actions := []string{TeamCreate, TeamRename, TeamDelete, TeamAddSeat, TeamRemoveSeat, TeamSetGrant, TeamSetGrantKinds, TeamRead}
	admin := TeamCaller{Admin: true, Manage: true, MembershipID: "admin"}
	for _, action := range actions {
		subject := TeamSubject{}
		if action == TeamAddSeat || action == TeamRemoveSeat {
			subject.Seat = "other"
		}

		if err := (AdminOnly{}).May(admin, subject, action); err != nil {
			t.Fatalf("admin %s: %v", action, err)
		}

		if err := (AdminOnly{}).May(TeamCaller{Operator: true}, subject, action); err != nil {
			t.Fatalf("operator %s: %v", action, err)
		}
	}
}
