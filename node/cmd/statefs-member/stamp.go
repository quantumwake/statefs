package main

import (
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// The writer stamp (SR-45). A row's own fields are whatever its client
// sent, so "identity": "reviewer" in a record proves nothing. These two
// fields are the member's, set on every append from the ticket the gate
// just verified, and they are what a reader may trust about who wrote a
// row:
//
//	_by   the verified ticket subject (the identity's username)
//	_act  the application that acted as that identity (act_as tickets only)
//
// Whatever a client sent under either name is removed first, so a row can
// never carry a writer it did not have. Stamping happens before the WAL
// append, so the leader's WAL, every replica and every scan carry the same
// values. A member running with tickets off (an open dev rig) verifies no
// one: it removes the client's values and stamps nothing, and a reader
// treats a row without _by as unproven, exactly like a row written before
// this change.
const (
	fieldBy  = "_by"
	fieldAct = "_act"
)

// stampWriter sets the writer fields on every record from the payload the
// gate verified. With tickets off the gate hands back the zero payload, so
// Sub is empty: the client's values are still removed and nothing is set.
func stampWriter(records []types.Record, p ticket.Payload) {
	for _, rec := range records {
		if rec == nil {
			continue
		}
		delete(rec, fieldBy)
		delete(rec, fieldAct)
		if p.Sub == "" {
			continue
		}
		rec[fieldBy] = p.Sub
		if p.Act != "" {
			rec[fieldAct] = p.Act
		}
	}
}
