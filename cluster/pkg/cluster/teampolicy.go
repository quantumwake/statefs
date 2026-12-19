// teampolicy.go — who may act on a team (RFC-0039 §6.3 rule 9).
//
// A route asks May. It does not read is_admin or manage for a team
// action. The first adapter is AdminOnly. A later role is a new
// adapter. The routes stay.
package cluster

import "errors"

// Team actions. The names are the rule 9 list.
const (
	TeamCreate        = "create"
	TeamRename        = "rename"
	TeamDelete        = "delete"
	TeamAddSeat       = "add_seat"
	TeamRemoveSeat    = "remove_seat"
	TeamSetGrant      = "set_grant"
	TeamSetGrantKinds = "set_grant_kinds"
	TeamRead          = "read"
)

// TeamCaller is the seat that asks. The route fills it from the token.
// Read, Write and Own are the caps a set_grant checks for the owner.
// Own is Can(own), so a manage cap counts as own. Manage stays its own
// field: rule 9 names it.
type TeamCaller struct {
	Operator     bool
	Admin        bool
	Manage       bool
	Application  bool
	MembershipID string
	Username     string
	Read         bool
	Write        bool
	Own          bool
}

// TeamSubject is the team the action names. Seat is the membership an
// add or a remove names. Username is that seat's name before the route
// has resolved it. CallerIsMember is true when the caller is in that
// team. NamespaceOwner is true when the caller is the owner seat of the
// namespace a set_grant names, in this organization. A sponsor is not
// the owner. A missing namespace is false. GrantAccess is the access a
// set would write. Empty means a delete.
type TeamSubject struct {
	Seat           string
	Username       string
	CallerIsMember bool
	NamespaceOwner bool
	GrantAccess    string
}

// Refusals from AdminOnly. The route shows the text.
var (
	ErrTeamApplication    = errors.New("an application cannot act on a team")
	ErrTeamSelfMembership = errors.New("a seat cannot change its own membership")
	ErrTeamManage         = errors.New("only an administrator with manage can do this")
	ErrTeamRead           = errors.New("a seat can read only its own teams")
	ErrTeamOwn            = errors.New("this credential lacks the own capability")
)

// TeamGrantCapError is a set_grant the owner may not write. The
// credential does not hold that access.
type TeamGrantCapError struct {
	Access string
}

// Error is the refusal the route shows.
func (e TeamGrantCapError) Error() string {
	return "this credential lacks the " + e.Access + " capability it would grant"
}

// TeamManagePolicy is the management port. nil error means the action
// is allowed.
type TeamManagePolicy interface {
	May(caller TeamCaller, subject TeamSubject, action string) error
}

// AdminOnly is the first adapter. The operator and an administrator
// with manage may do each action. The owner of a namespace may set or
// remove a team grant on that namespace when the credential holds own,
// up to the other caps the caller holds, and may not set kinds. A seat
// may read a team it is in. An application may not. A seat may not add
// or remove itself.
type AdminOnly struct{}

// holds reports whether the credential carries access.
func (c TeamCaller) holds(access string) bool {
	switch access {
	case GrantRead:
		return c.Read
	case GrantWrite:
		return c.Write
	default:
		return false
	}
}

// May answers whether caller may do action on subject.
func (AdminOnly) May(caller TeamCaller, subject TeamSubject, action string) error {
	if caller.Application {
		return ErrTeamApplication
	}

	if action == TeamAddSeat || action == TeamRemoveSeat {
		if subject.Seat != "" && subject.Seat == caller.MembershipID {
			return ErrTeamSelfMembership
		}

		if subject.Username != "" && caller.Username != "" && subject.Username == caller.Username {
			return ErrTeamSelfMembership
		}
	}

	if caller.Operator || (caller.Admin && caller.Manage) {
		return nil
	}

	// The owner row of rule 9. It needs own, as a direct grant does.
	// Kinds stay with set_grant_kinds, which this branch does not
	// allow. A delete has no access to hold.
	if action == TeamSetGrant && subject.NamespaceOwner {
		if !caller.Own {
			return ErrTeamOwn
		}

		if subject.GrantAccess == "" || caller.holds(subject.GrantAccess) {
			return nil
		}

		return TeamGrantCapError{Access: subject.GrantAccess}
	}

	if action == TeamRead && subject.CallerIsMember {
		return nil
	}

	if action == TeamRead {
		return ErrTeamRead
	}

	return ErrTeamManage
}

// TeamPolicyFake is the in-memory adapter. It gives the same answers
// as AdminOnly. Route tests use it so a later adapter can replace it
// without a change to those tests.
type TeamPolicyFake struct{}

// May delegates to AdminOnly.
func (TeamPolicyFake) May(caller TeamCaller, subject TeamSubject, action string) error {
	return AdminOnly{}.May(caller, subject, action)
}
