package api

import (
	"errors"
	"fmt"
)

var (
	errSessionUnauthorized         = errors.New("session unauthorized")
	errSessionLacksSecondFactor    = errors.New("the second factor is missing")
	errIdentityProviderUnavailable = errors.New("identity provider unavailable")
	errUserStoreUnavailable        = errors.New("user store unavailable")
	errKratosIdentityUnmapped      = errors.New("kratos identity unmapped")
	errKratosSessionNotFound       = errors.New("kratos session not found")

	// errAccountNotLinked: the verified address has an account that no identity
	// is linked to, and linking by address is switched off.
	errAccountNotLinked         = fmt.Errorf("%w: auto-link by email is disabled", errKratosIdentityUnmapped)
	errKratosInvalidCredentials = errors.New("kratos invalid credentials")
	errKratosIdentityConflict   = errors.New("kratos identity conflict")
	errKratosInvalidInput       = errors.New("kratos invalid input")
)

func IsIdentityProviderUnavailableError(err error) bool {
	return errors.Is(err, errIdentityProviderUnavailable)
}

func IsKratosIdentityUnmappedError(err error) bool {
	return errors.Is(err, errKratosIdentityUnmapped)
}

func IsKratosSessionNotFoundError(err error) bool {
	return errors.Is(err, errKratosSessionNotFound)
}

func IsKratosInvalidCredentialsError(err error) bool {
	return errors.Is(err, errKratosInvalidCredentials)
}

func IsKratosIdentityConflictError(err error) bool {
	return errors.Is(err, errKratosIdentityConflict)
}

func IsKratosInvalidInputError(err error) bool {
	return errors.Is(err, errKratosInvalidInput)
}
