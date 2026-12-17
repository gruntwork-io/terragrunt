// Package valuesblock decodes the values block of a unit or stack config and resolves the values a component is given
// against it.
//
// A values block declares each value the component accepts with a value block, which may set a type constraint, a
// default, a description, whether a supplied null stays null, and validation rules:
//
//	values {
//	  value "tags" {
//	    type    = map(string)
//	    default = {}
//
//	    validation {
//	      condition     = length(values.tags) <= 50
//	      error_message = "A resource takes at most 50 tags."
//	    }
//	  }
//	}
//
// Resolution rejects keys the block does not declare, converts each supplied value to its type, checks it against the
// validation rules of its declaration, fills in defaults and reports required values that nothing sets.
package valuesblock
