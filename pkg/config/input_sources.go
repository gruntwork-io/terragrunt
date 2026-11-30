package config

import (
	"maps"
	"path/filepath"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/valuesblock"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
)

// recordInputSources sets cfg.InputSources to where file sets each input of cfg, in the inputs attribute or a
// variables block.
//
// cfg is the config parsed from file alone, before any include or autoinclude merges into it.
func (cfg *TerragruntConfig) recordInputSources(file *hclparse.File) error {
	place := sourcePlace{source: file.Bytes, file: runcfg.InputInConfig}
	if filepath.Base(file.ConfigPath) == DefaultAutoIncludeFile {
		place.file = runcfg.InputInAutoInclude
	}

	if len(cfg.Inputs) == 0 && len(cfg.Variables) == 0 {
		return nil
	}

	sources := make(map[string]runcfg.InputSource, len(cfg.Inputs))

	if len(cfg.Inputs) > 0 {
		attr, err := inputsAttr(file.Body)
		if err != nil {
			return err
		}

		place.addSources(sources, attr, cfg.Inputs, runcfg.SetByInputsAttribute)
	}

	if len(cfg.Variables) > 0 {
		blocks, err := file.Blocks(MetadataVariables, true)
		if err != nil {
			return err
		}

		for _, block := range cfg.Variables {
			if len(block.Inputs) == 0 {
				continue
			}

			attr, err := inputsAttr(blocks[block.BlockIndex].Body)
			if err != nil {
				return err
			}

			place.addSources(sources, attr, block.Inputs, runcfg.SetByVariablesBlock)
		}
	}

	cfg.InputSources = sources

	return nil
}

// sourcePlace is the file that sets inputs, as each [runcfg.InputSource] records it.
type sourcePlace struct {
	source []byte
	file   runcfg.InputFile
}

// addSources adds to sources where attr, an inputs attribute that setter holds, sets each of inputs.
func (place sourcePlace) addSources(
	sources map[string]runcfg.InputSource,
	attr *hcl.Attribute,
	inputs map[string]any,
	setter runcfg.InputSetter,
) {
	pairs := literalPairs(attr.Expr)

	for name := range inputs {
		source := runcfg.InputSource{
			Source:  place.source,
			Subject: attr.NameRange,
			Setter:  setter,
			File:    place.file,
		}

		if pair, found := pairs[name]; found {
			source.Subject = pair.Key.Range()

			if _, native := pair.Key.(hclsyntax.Expression); native {
				source.Definition = hcl.RangeBetween(pair.Key.Range(), pair.Value.Range())
			}
		}

		sources[name] = source
	}
}

// literalPairs returns the pairs of the object expression expr with a literal key, keyed by that key. It is empty when
// expr is computed, such as a merge call.
func literalPairs(expr hcl.Expression) map[string]hcl.KeyValuePair {
	pairs, diags := hcl.ExprMap(expr)
	if diags.HasErrors() {
		return nil
	}

	literal := make(map[string]hcl.KeyValuePair, len(pairs))

	for _, pair := range pairs {
		name, ok := valuesblock.LiteralKey(pair.Key)
		if !ok {
			continue
		}

		literal[name] = pair
	}

	return literal
}

// inputsAttr returns the inputs attribute of body. Callers pass a body whose decoded config has at least one input, so
// the attribute is there.
func inputsAttr(body hcl.Body) (*hcl.Attribute, error) {
	schema := &hcl.BodySchema{Attributes: []hcl.AttributeSchema{{Name: MetadataInputs}}}

	content, _, diags := body.PartialContent(schema)
	if diags.HasErrors() {
		return nil, diags
	}

	return content.Attributes[MetadataInputs], nil
}

// mergeInputSources returns the sources of target with the sources of source over them, as the inputs of source
// override the inputs of target in a merge.
func mergeInputSources(target, source map[string]runcfg.InputSource) map[string]runcfg.InputSource {
	if len(source) == 0 {
		return target
	}

	merged := make(map[string]runcfg.InputSource, len(target)+len(source))
	maps.Copy(merged, target)
	maps.Copy(merged, source)

	return merged
}
