// Package iacargs provides types and utilities for handling IaC (tofu/terraform) CLI arguments.
package iacargs

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// minFlagLen is the minimum length for a valid flag (e.g., "-x" has length 2)
	minFlagLen = 2

	// CommandNameDestroy is the terraform destroy command name
	CommandNameDestroy = "destroy"

	commandNameApply = "apply"
	destroyFlagName  = "-" + CommandNameDestroy
)

const (
	// SingleDashFlag rewrites `--flag` to `-flag`.
	SingleDashFlag NormalizeActsType = iota
	// DoubleDashFlag rewrites `-flag` to `--flag`.
	DoubleDashFlag
)

var (
	singleDashRegexp = regexp.MustCompile(`^-([^-]|$)`)
	doubleDashRegexp = regexp.MustCompile(`^--([^-]|$)`)
)

// NormalizeActsType is a rewrite that [IacArgs.Normalize] applies to each flag.
type NormalizeActsType byte

// valueTakingFlags is the set of flags whose value may follow as a separate argument.
//
// The set applies to every command, so a name that is a boolean flag in one command
// still takes a following non-flag argument as its value.
var valueTakingFlags = map[string]struct{}{
	"backend-config":      {},
	"backup":              {},
	"backup-out":          {},
	"chdir":               {},
	"cloud-run":           {},
	"config":              {},
	"deprecation":         {},
	"exclude":             {},
	"exclude-file":        {},
	"filter":              {},
	"format":              {},
	"from-module":         {},
	"fs-mirror":           {},
	"generate-config-out": {},
	"id":                  {},
	"json-into":           {},
	"junit-xml":           {},
	"lint":                {},
	"lock-timeout":        {},
	"lockfile":            {},
	"module":              {},
	"module-depth":        {},
	"net-mirror":          {},
	"oci-mirror":          {},
	"out":                 {},
	"parallelism":         {},
	"plan":                {},
	"platform":            {},
	"plugin-dir":          {},
	"replace":             {},
	"scope":               {},
	"state":               {},
	"state-out":           {},
	"target":              {},
	"target-file":         {},
	"test-directory":      {},
	"type":                {},
	"var":                 {},
	"var-file":            {},
}

// normalizeFlag strips leading dashes from a flag name.
func normalizeFlag(flag string) string {
	return strings.TrimLeft(flag, "-")
}

// isFlag returns true if the string starts with "-" (is a flag token).
func isFlag(s string) bool {
	return strings.HasPrefix(s, "-")
}

// IacArgs represents parsed IaC (tofu/terraform) CLI arguments
// with separate command, flags, and arguments fields.
// Provides a builder pattern for constructing CLI arguments.
//
// Structure: [Command] [SubCommand...] [Flags...] [Arguments...]
// - Command: main terraform command (e.g., "apply", "providers")
// - SubCommand: non-flag args before any flags (e.g., "lock" in "providers lock")
// - Flags: all flags with their values
// - Arguments: non-flag args after flags (e.g., plan files)
type IacArgs struct {
	Command    string   // e.g., "apply", "plan", "providers"
	SubCommand []string // e.g., "lock" in "providers lock -platform=..."
	Flags      []string // e.g., "-input=false", "-auto-approve"
	Arguments  []string // e.g., plan files, resource addresses
}

// New creates IacArgs from strings, parsing command/flags/arguments.
func New(args ...string) *IacArgs {
	result := &IacArgs{
		SubCommand: make([]string, 0),
		Flags:      make([]string, 0),
		Arguments:  make([]string, 0),
	}
	result.parse(args)

	return result
}

// SetCommand sets the command and returns self for chaining.
func (a *IacArgs) SetCommand(cmd string) *IacArgs {
	a.Command = cmd

	return a
}

// AppendFlag adds flag(s) and returns self for chaining.
func (a *IacArgs) AppendFlag(flags ...string) *IacArgs {
	a.Flags = append(a.Flags, flags...)

	return a
}

// InsertFlag inserts flag(s) at position and returns self for chaining.
func (a *IacArgs) InsertFlag(pos int, flags ...string) *IacArgs {
	a.Flags = slices.Insert(a.Flags, pos, flags...)

	return a
}

// AppendArgument adds argument(s) and returns self for chaining.
func (a *IacArgs) AppendArgument(args ...string) *IacArgs {
	a.Arguments = append(a.Arguments, args...)

	return a
}

// InsertArgument inserts an argument at position and returns self for chaining.
func (a *IacArgs) InsertArgument(pos int, arg string) *IacArgs {
	a.Arguments = slices.Insert(a.Arguments, pos, arg)

	return a
}

// InsertArguments inserts arguments at position and returns self for chaining.
func (a *IacArgs) InsertArguments(pos int, args ...string) *IacArgs {
	a.Arguments = slices.Insert(a.Arguments, pos, args...)

	return a
}

// AppendSubCommand adds subcommand(s) and returns self for chaining.
func (a *IacArgs) AppendSubCommand(subs ...string) *IacArgs {
	a.SubCommand = append(a.SubCommand, subs...)

	return a
}

// AddFlagIfNotPresent adds a flag only if not already present.
func (a *IacArgs) AddFlagIfNotPresent(flag string) *IacArgs {
	if !slices.Contains(a.Flags, flag) {
		a.Flags = append(a.Flags, flag)
	}

	return a
}

// HasFlag checks if flag exists (handles -flag, --flag and -flag=value formats).
// Note: Values starting with "-" (like -module.resource) are indistinguishable from flags.
func (a *IacArgs) HasFlag(name string) bool {
	target := normalizeFlag(name)

	return slices.ContainsFunc(a.Flags, func(f string) bool {
		if !isFlag(f) {
			return false
		}

		return normalizeFlag(extractFlagName(f)) == target
	})
}

// RemoveFlag removes a flag by name (handles -flag, --flag, -flag=value, and space-separated -flag value).
func (a *IacArgs) RemoveFlag(name string) *IacArgs {
	newFlags := make([]string, 0, len(a.Flags))
	target := normalizeFlag(name)

	for i := 0; i < len(a.Flags); i++ {
		f := a.Flags[i]

		// Only treat tokens starting with "-" as potential flags
		if !isFlag(f) {
			newFlags = append(newFlags, f)
			continue
		}

		current := normalizeFlag(extractFlagName(f))

		if current == target {
			// Skip value too if: no =value, next entry is a value, and it's a known value-taking flag
			hasNextValue := !strings.Contains(f, "=") && i+1 < len(a.Flags) &&
				!strings.HasPrefix(a.Flags[i+1], "-")
			if _, takesValue := valueTakingFlags[current]; hasNextValue && takesValue {
				i++ // skip the value
			}

			continue
		}

		newFlags = append(newFlags, f)
	}

	a.Flags = newFlags

	return a
}

// HasPlanFile checks if a plan file is already specified in args.
// Checks for -out= flag (plan command) or any argument present (apply/destroy).
func (a *IacArgs) HasPlanFile() bool {
	// Check for -out= flag (used with plan command)
	if a.HasFlag("out") {
		return true
	}

	// For apply/destroy: any argument is assumed to be a plan file
	// (can't reliably check file existence - path may be relative or created later)
	return len(a.Arguments) > 0
}

// MergeFlags merges flags from another IacArgs, adding only flags not already present.
// Handles both -flag=value and space-separated -flag value formats.
// Returns self for chaining.
func (a *IacArgs) MergeFlags(other *IacArgs) *IacArgs {
	for i := 0; i < len(other.Flags); i++ {
		flag := other.Flags[i]

		// Check if this is a flag with space-separated value
		hasValue := i+1 < len(other.Flags) &&
			!strings.HasPrefix(other.Flags[i+1], "-") &&
			!strings.Contains(flag, "=") &&
			strings.HasPrefix(flag, "-")

		if hasValue {
			value := other.Flags[i+1]
			if !a.hasFlagWithValue(flag, value) {
				a.Flags = append(a.Flags, flag, value)
			}

			i++ // skip the value in iteration

			continue
		}

		if a.Contains(flag) {
			continue
		}

		a.Flags = append(a.Flags, flag)
	}

	return a
}

// hasFlagWithValue checks if a flag with specific value exists in either format.
func (a *IacArgs) hasFlagWithValue(flag, value string) bool {
	// Check -flag=value format
	if slices.Contains(a.Flags, flag+"="+value) {
		return true
	}

	// Check space-separated format: find flag and verify next element is value
	if i := slices.Index(a.Flags, flag); i >= 0 && i+1 < len(a.Flags) {
		return a.Flags[i+1] == value
	}

	return false
}

// Slice returns args in correct order: [command] [flags...] [arguments...]
func (a *IacArgs) Slice() []string {
	result := make([]string, 0, 1+len(a.SubCommand)+len(a.Flags)+len(a.Arguments))

	if a.Command != "" {
		result = append(result, a.Command)
	}

	result = append(result, a.SubCommand...)
	result = append(result, a.Flags...)
	result = append(result, a.Arguments...)

	return result
}

// Clone returns a deep copy of IacArgs.
// Note: This performs a deep copy of slices (Command, SubCommand, Flags, Arguments).
// If IacArgs is extended with pointer fields or nested structs in the future,
// this method must be updated to ensure deep copying of those fields as well.
func (a *IacArgs) Clone() *IacArgs {
	return &IacArgs{
		Command:    a.Command,
		SubCommand: slices.Clone(a.SubCommand),
		Flags:      slices.Clone(a.Flags),
		Arguments:  slices.Clone(a.Arguments),
	}
}

// First returns the command (first element).
func (a *IacArgs) First() string {
	return a.Command
}

// Second returns the second element (first subcommand, first flag, or first argument).
func (a *IacArgs) Second() string {
	if len(a.SubCommand) > 0 {
		return a.SubCommand[0]
	}

	if len(a.Flags) > 0 {
		return a.Flags[0]
	}

	if len(a.Arguments) > 0 {
		return a.Arguments[0]
	}

	return ""
}

// Last returns the last element (last argument, or last flag, or command).
func (a *IacArgs) Last() string {
	if len(a.Arguments) > 0 {
		return a.Arguments[len(a.Arguments)-1]
	}

	if len(a.Flags) > 0 {
		return a.Flags[len(a.Flags)-1]
	}

	return a.Command
}

// Tail returns everything except the command (subcommand, flags, and arguments) as a slice.
func (a *IacArgs) Tail() []string {
	result := make([]string, 0, len(a.SubCommand)+len(a.Flags)+len(a.Arguments))
	result = append(result, a.SubCommand...)
	result = append(result, a.Flags...)
	result = append(result, a.Arguments...)

	return result
}

// Contains checks if the args contain the target (in command, subcommand, flags, or arguments).
func (a *IacArgs) Contains(target string) bool {
	return a.Command == target ||
		slices.Contains(a.SubCommand, target) ||
		slices.Contains(a.Flags, target) ||
		slices.Contains(a.Arguments, target)
}

// Normalize formats the flags according to the given actions.
func (a *IacArgs) Normalize(acts ...NormalizeActsType) *IacArgs {
	result := a.Clone()
	result.Flags = make([]string, 0, len(a.Flags))

	for _, flag := range a.Flags {
		normalized := flag

		for _, act := range acts {
			switch act {
			case SingleDashFlag:
				if doubleDashRegexp.MatchString(normalized) {
					normalized = normalized[1:]
				}
			case DoubleDashFlag:
				if singleDashRegexp.MatchString(normalized) {
					normalized = "-" + normalized
				}
			}
		}

		result.Flags = append(result.Flags, normalized)
	}

	return result
}

// IsDestroyCommand returns true if this represents a destroy operation.
// It checks both the command name and the destroy flag, as [HasDestroyFlag] reads it.
func (a *IacArgs) IsDestroyCommand(cmd string) bool {
	return cmd == CommandNameDestroy || HasDestroyFlag(a.Flags)
}

// IsDestroy reports whether cmd destroys infrastructure: `destroy`, or `apply` with the destroy flag set.
//
// Unlike [IacArgs.IsDestroyCommand], it is false for `plan` with the destroy flag, which only plans a destroy.
func (a *IacArgs) IsDestroy(cmd string) bool {
	return cmd == CommandNameDestroy || (cmd == commandNameApply && HasDestroyFlag(a.Flags))
}

// CommandName returns the name that command lists in configuration match cmd against, such as
// `exclude` actions and the commands of hooks and `extra_arguments`.
// It is `destroy` when [IacArgs.IsDestroy] reports a destroy, and cmd otherwise.
func (a *IacArgs) CommandName(cmd string) string {
	if a.IsDestroy(cmd) {
		return CommandNameDestroy
	}

	return cmd
}

// HasDestroyFlag reports whether args set the destroy flag to true, as [HasBoolFlag] reads it.
func HasDestroyFlag(args []string) bool {
	return HasBoolFlag(args, destroyFlagName)
}

// IsDestroyFlag reports whether arg is the destroy flag, with one dash or two and with any value.
func IsDestroyFlag(arg string) bool {
	_, ok := boolFlagValue(arg, destroyFlagName)

	return ok
}

// HasBoolFlag reports whether args set the boolean flag name to true.
//
// name is the single-dash spelling, such as `-detailed-exitcode`. It reads the flag as tofu does:
// the double-dash spelling is the same flag, a value is parsed with [strconv.ParseBool], and the last occurrence wins.
func HasBoolFlag(args []string, name string) bool {
	set := false

	for _, arg := range args {
		if value, ok := boolFlagValue(arg, name); ok {
			set = value
		}
	}

	return set
}

func boolFlagValue(arg, name string) (value, ok bool) {
	argName, raw, hasValue := strings.Cut(arg, "=")
	if argName != name && argName != "-"+name {
		return false, false
	}

	if !hasValue {
		return true, true
	}

	parsed, err := strconv.ParseBool(raw)

	return err == nil && parsed, true
}

// parse parses raw args into Command/SubCommand/Flags/Arguments.
// Known terraform subcommands before any flags go to SubCommand (stay in place).
// Other non-flag args go to Arguments (appear at end).
func (a *IacArgs) parse(args []string) {
	skipNext := false
	seenFlag := false

	for i, arg := range args {
		if skipNext {
			skipNext = false

			continue
		}

		if strings.HasPrefix(arg, "-") {
			seenFlag = true
			skipNext = a.processFlag(arg, args, i)

			continue
		}

		if a.Command == "" {
			a.Command = arg

			continue
		}

		// Known subcommands before flags -> SubCommand (e.g., "lock" in "providers lock")
		if !seenFlag && IsKnownSubCommand(arg) {
			a.SubCommand = append(a.SubCommand, arg)
			continue
		}

		// All other non-flag args -> Arguments (e.g., plan files, resource addresses)
		a.Arguments = append(a.Arguments, arg)
	}
}

// knownSubCommands lists terraform subcommands that appear after the main command.
// These should NOT be reordered to the end like plan files.
// Maintainers: Add new OpenTofu/Terraform subcommands here as they are introduced.
var knownSubCommands = []string{
	// providers subcommands
	"lock", "mirror", "schema",
	// state subcommands
	"list", "mv", "pull", "push", "replace-provider", "rm", "show",
	// workspace subcommands
	"delete", "new", "select",
	// force-unlock takes an argument, not a subcommand
}

// IsKnownSubCommand returns true if arg is a known terraform subcommand.
func IsKnownSubCommand(arg string) bool {
	return slices.Contains(knownSubCommands, arg)
}

// processFlag handles flag parsing, returns true if next arg should be skipped.
// Unknown flags are assumed to be boolean. Only known value-taking flags consume the next arg.
func (a *IacArgs) processFlag(arg string, args []string, i int) bool {
	// Malformed flag (just "-" or empty), or flag with inline value (-flag=value)
	if len(arg) < minFlagLen || strings.Contains(arg, "=") {
		a.Flags = append(a.Flags, arg)
		return false
	}

	// Known value-taking flag with next arg available that looks like a value
	flagName := normalizeFlag(extractFlagName(arg))
	hasNextValue := i+1 < len(args) && !strings.HasPrefix(args[i+1], "-")

	if _, takesValue := valueTakingFlags[flagName]; takesValue && hasNextValue {
		a.Flags = append(a.Flags, arg, args[i+1])
		return true
	}

	// Unknown flags and boolean flags are self-contained
	a.Flags = append(a.Flags, arg)

	return false
}

// extractFlagName gets flag name before = if present.
func extractFlagName(arg string) string {
	name, _, _ := strings.Cut(arg, "=")
	return name
}
