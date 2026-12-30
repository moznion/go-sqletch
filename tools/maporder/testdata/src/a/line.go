package a

//line renamed.go:1

func markUnderLineDirective(m map[string]int) {
	//maporder:ok the sink is a set
	for k := range m {
		sink(k)
	}
}
