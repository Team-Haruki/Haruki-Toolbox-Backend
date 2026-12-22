// Package nuverserestore loads Nuverse AVSC schemas and restores positional
// Suite records, MYSEKAI harvest records, and column-oriented compact data.
//
// SuiteRestorer never refuses a document for not matching the schema: it leaves
// what does not fit as the game sent it, restores the rest and reports both.
// MysekaiRestorer validates typed harvest layouts and performs copy-on-write
// restoration with per-region schema fingerprints. CompactOptions controls
// column and enum expansion. These formats share a package, while retaining
// their distinct validation, mutation, and missing-value semantics.
package nuverserestore
