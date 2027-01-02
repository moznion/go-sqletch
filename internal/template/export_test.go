package template

import "github.com/moznion/go-sqletch/internal/dialect"

// Joins reports whether the scanner takes right, composed directly behind
// left, for text that joins left's last token. It is asked directly
// because no template holds every pair: where the engine has variables of
// the form @name, a letter behind an end marker belongs to its word.
func Joins(p dialect.LexerProfile, left, right string) bool {
	fs := &fileScan{profile: p}
	t, ok := fs.tailOf(fs.withPlaceholders(left))
	return ok && fs.joins(t, fs.headOf(fs.withPlaceholders(right)))
}
