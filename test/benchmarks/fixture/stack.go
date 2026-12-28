package fixture

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ValuesBlock says whether the catalog unit of a [WriteStack] fixture declares a values block.
type ValuesBlock int

const (
	// WithoutValuesBlock is a catalog unit that reads its values without declaring them.
	WithoutValuesBlock ValuesBlock = iota
	// WithValuesBlock is a catalog unit that declares every value it reads.
	WithValuesBlock
)

// LiveDir is the directory under a [WriteStack] fixture that holds its terragrunt.stack.hcl.
const LiveDir = "live"

// CatalogUnitDir is the directory under a [WriteStack] fixture that holds the unit every unit block generates from.
const CatalogUnitDir = "catalog/units/app"

const (
	valuesBlock = `values {
  value "name" {
    type = string
  }

  value "instance_count" {
    type    = number
    default = 1
  }

  value "tags" {
    type    = map(string)
    default = {}
  }
}

`

	catalogUnitInputs = `inputs = {
  name           = values.name
  instance_count = values.instance_count
  tags           = values.tags
}
`

	stackUnitBlock = `unit %[1]q {
  source = "../catalog/units/app"
  path   = %[1]q

  values = {
    name           = %[1]q
    instance_count = 2
    tags           = { team = "benchmark" }
  }
}

`
)

// WriteStack creates dir and fills it with a catalog unit at [CatalogUnitDir] and, in [LiveDir], a
// terragrunt.stack.hcl whose given number of unit blocks each generate that unit and set every value it reads. Every
// file it writes is [FileAge] old.
//
// Returns [ErrUnitCount] when units is outside 1 to [MaxUnits].
func WriteStack(dir string, block ValuesBlock, units int) error {
	if units < 1 || units > MaxUnits {
		return fmt.Errorf("%w: %d", ErrUnitCount, units)
	}

	catalogDir := filepath.Join(dir, filepath.FromSlash(CatalogUnitDir))
	liveDir := filepath.Join(dir, LiveDir)

	for _, d := range []string{catalogDir, liveDir} {
		if err := os.MkdirAll(d, dirPermissions); err != nil {
			return err
		}
	}

	modTime := time.Now().Add(-FileAge)

	unitConfig := catalogUnitInputs
	if block == WithValuesBlock {
		unitConfig = valuesBlock + catalogUnitInputs
	}

	if err := writeFile(filepath.Join(catalogDir, "terragrunt.hcl"), unitConfig, modTime); err != nil {
		return err
	}

	if err := writeFile(filepath.Join(catalogDir, "main.tf"), unitModule, modTime); err != nil {
		return err
	}

	var stack strings.Builder
	for index := range units {
		fmt.Fprintf(&stack, stackUnitBlock, UnitName(index))
	}

	return writeFile(filepath.Join(liveDir, "terragrunt.stack.hcl"), stack.String(), modTime)
}
