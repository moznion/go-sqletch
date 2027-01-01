package dialect

// ParseDepth is parseDepth without a limit, for the external tests.
func ParseDepth(profile LexerProfile, sql string) int {
	depth, _ := parseDepth(profile, sql, 1<<62)
	return depth
}
