package config

import (
	"sync"

	"github.com/zclconf/go-cty/cty"
)

const (
	commandsAttrAcceptVars        = "accept_vars"
	commandsAttrAcceptLocking     = "accept_locking"
	commandsAttrAcceptInput       = "accept_input"
	commandsAttrAcceptParallelism = "accept_parallelism"
)

var commandsVariable = sync.OnceValue(func() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		commandsAttrAcceptVars:        stringListVal(TerraformCommandsNeedVars),
		commandsAttrAcceptLocking:     stringListVal(TerraformCommandsNeedLocking),
		commandsAttrAcceptInput:       stringListVal(TerraformCommandsNeedInput),
		commandsAttrAcceptParallelism: stringListVal(TerraformCommandsNeedParallelism),
	})
})
