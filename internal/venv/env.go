package venv

import (
	"maps"
	"slices"
	"strings"
)

// WithEnv returns a copy of v whose shell environment is env. It panics
// with [ErrVenvEnvNil] on a nil env so the result always satisfies
// [Venv.RequireEnv].
func (v *Venv) WithEnv(env map[string]string) *Venv {
	if env == nil {
		panic(ErrVenvEnvNil)
	}

	c := *v
	c.Env = env
	c.baseEnv = nil

	return &c
}

// WithEnvCloned returns a copy of v whose Env is an independent clone. Fan-out
// paths that process units one at a time hand each unit a clone so
// per-unit mutations (obtained credentials, TF_VAR_* contributions) never
// leak into sibling units. It panics with [ErrVenvEnvUnset], per
// [Venv.RequireEnv], when Env is nil.
func (v *Venv) WithEnvCloned() *Venv {
	v.RequireEnv()

	c := v.WithEnv(maps.Clone(v.Env))
	c.baseEnv = v.baseEnv

	return c
}

// SnapshotBaseEnv records the current Env as the base environment (before
// per-unit auth-provider-cmd credentials are layered onto Env) if no base
// environment has been recorded yet.
func (v *Venv) SnapshotBaseEnv() {
	v.RequireEnv()

	if v.baseEnv == nil {
		v.baseEnv = maps.Clone(v.Env)
	}
}

// WithBaseEnv returns a copy of v whose Env is an independent clone of the
// base environment recorded by [Venv.SnapshotBaseEnv], or [Venv.WithEnvCloned]
// if no base environment was recorded.
func (v *Venv) WithBaseEnv() *Venv {
	v.RequireEnv()

	if v.baseEnv == nil {
		return v.WithEnvCloned()
	}

	c := v.WithEnv(maps.Clone(v.baseEnv))
	c.baseEnv = v.baseEnv

	return c
}

// RequireEnv panics with [ErrVenvEnvUnset] when Env is nil, guarding
// functions that write into the shared environment.
func (v *Venv) RequireEnv() {
	if v.Env == nil {
		panic(ErrVenvEnvUnset)
	}
}

// RequireEnvMap panics with [ErrVenvEnvUnset] when env is nil. A nil map reads
// as empty rather than failing, so a function handed one would resolve every
// lookup to "" and report a run that simply found no environment. Callers that
// take an environment as a parameter assert it here.
func RequireEnvMap(env map[string]string) {
	if env == nil {
		panic(ErrVenvEnvUnset)
	}
}

// Environ turns an environment map back into os.Environ-style KEY=VALUE
// entries, sorted so the result does not vary with map iteration order. It is
// the inverse of [ParseEnviron].
func Environ(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}

	slices.Sort(out)

	return out
}

// ParseEnviron turns os.Environ-style KEY=VALUE entries into a map, splitting
// on the first "=" after the leading byte. That leading byte is skipped so the
// Windows per-drive working-directory variables, whose names begin with "="
// (e.g. "=C:"), keep their names intact. Entries without a separator are dropped.
func ParseEnviron(environ []string) map[string]string {
	out := make(map[string]string, len(environ))

	for _, entry := range environ {
		if entry == "" {
			continue
		}

		i := strings.IndexByte(entry[1:], '=')
		if i < 0 {
			continue
		}

		out[entry[:i+1]] = entry[i+2:]
	}

	return out
}
