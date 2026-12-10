package internal

// MAQ-304 proof fixture: a deliberately broken file, pushed by the operator
// to turn the merge queue's quality gate red so the MAQ-331 gate-failure
// re-open transition arms a real fixer leg inside a VM. The fixer removes
// this file; the fixture comment is the tell in the run-log.
func GateBreak( {
