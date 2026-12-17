package hclparse

// VariableRoots is the set of root names of the variables some HCL references. The zero value is the set of HCL that
// may reference any variable.
//
// A root name in the set may still go unread, as when a `for` expression binds a variable of that name.
type VariableRoots struct {
	names map[string]struct{}
}

// AnyVariableRoots returns the set of HCL that may reference any variable.
func AnyVariableRoots() VariableRoots {
	return VariableRoots{}
}

// References reports whether the HCL may reference a variable rooted at name.
func (roots VariableRoots) References(name string) bool {
	if roots.names == nil {
		return true
	}

	_, referenced := roots.names[name]

	return referenced
}
