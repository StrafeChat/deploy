module github.com/StrafeChat/deploy/regions/cdc-reader

go 1.27.5

replace github.com/gocql/gocql => github.com/scylladb/gocql v1.20.0

require (
	github.com/gocql/gocql v1.17.0
	github.com/scylladb/scylla-cdc-go v1.2.2-0.20261208132149-0b528195ae18
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/klauspost/compress v1.20.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	gopkg.in/inf.v0 v0.9.1 // indirect
)
