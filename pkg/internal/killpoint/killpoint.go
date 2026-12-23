// Package killpoint names the steps at which a crash test stops the process.
// Nothing sets Hook in production, and a step then costs one nil check.
package killpoint

// The steps of wal.Create. A crash after each one leaves a different state
// on disk, and recovery must be able to go on from all of them.
const (
	WALStaged    = "wal-staged"    // the staging file exists, with no header
	WALHeader    = "wal-header"    // the header is durable, under the staging name
	WALLinked    = "wal-linked"    // the file has its own name and the staging name
	WALPublished = "wal-published" // the file has its own name, not yet durable
)

// Hook is called with the name of each step. A test sets it before the first
// engine opens, and not while one runs.
var Hook func(step string)

// At marks one step.
func At(step string) {
	if Hook == nil {
		return
	}

	Hook(step)
}
