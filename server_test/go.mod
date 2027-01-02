module firecrest/server_test

go 1.25.5

require (
	github.com/golang-sql/civil v0.0.0-20220223132316-b832511892a9
	github.com/klauspost/compress v1.20.1
	github.com/microsoft/go-mssqldb v1.12.0
	github.com/shopspring/decimal v1.4.0
	golang.org/x/crypto v0.55.0
)

require (
	github.com/golang-sql/sqlexp v0.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
)

require (
	firecrest/arbiter/standin v0.0.0
	golang.org/x/sys v0.47.0 // indirect
	golang.org/x/text v0.41.0 // indirect
)

replace firecrest/arbiter/standin => ../arbiter/standin
