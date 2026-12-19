module github.com/quantumwake/statefs/cluster

go 1.25.0

require (
	github.com/lib/pq v1.10.9
	github.com/quantumwake/statefs/coord v0.0.0-00010101000000-000000000000
)

require (
	github.com/quantumwake/statefs v0.0.0
	golang.org/x/crypto v0.54.0
	golang.org/x/text v0.40.0
)

require golang.org/x/sys v0.47.0 // indirect

// Monorepo-local until the coord/v0.1.0 tag is cut - drop at tag time.
replace github.com/quantumwake/statefs/coord => ../coord

replace github.com/quantumwake/statefs => ../
