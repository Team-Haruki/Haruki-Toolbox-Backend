// Package idp contains the Ent schema of the identity state database: logins,
// login transactions, logout requests and login sessions of the identity
// provider. It is a database of its own and knows nothing of the toolbox, so that
// it can move to another service as a whole.
package idp

//go:generate go run -mod=mod ./cmd/entc.go
