package runcfg

import "github.com/hashicorp/hcl/v2"

// InputSource is where a config file sets one input.
type InputSource struct {
	// Source is the content of the file that sets the input.
	Source []byte
	// Subject is the key that sets the input, or the name of the `inputs` attribute when its map is computed, such
	// as a merge call. Its Filename is the file that sets the input.
	Subject hcl.Range
	// Definition is the key and value that set the input, in native HCL syntax. It is the zero range when the map is
	// computed or the file is JSON.
	Definition hcl.Range
	// Setter is the attribute or block that sets the input.
	Setter InputSetter
	// File is the kind of file that sets the input.
	File InputFile
}

// InputSetter is the attribute or block that sets an input.
type InputSetter int

const (
	// SetByInputsAttribute is the `inputs` attribute of a file.
	SetByInputsAttribute InputSetter = iota
	// SetByVariablesBlock is a `variables` block of a file.
	SetByVariablesBlock
)

// InputFile is the kind of file that sets an input.
type InputFile int

const (
	// InputInConfig is a unit config or a file it includes.
	InputInConfig InputFile = iota
	// InputInAutoInclude is the terragrunt.autoinclude.hcl file that stack generation writes from the `autoinclude`
	// block of a stack file.
	InputInAutoInclude
)
