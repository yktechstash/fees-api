// Package money represents Amounts as whole micros (millionths of a currency's
// major unit) so that arithmetic is exact. Fees never rounds or converts
// currencies: every Amount stays in the Currency it was recorded in.
package money
