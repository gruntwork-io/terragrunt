package config

import (
	"fmt"
	"strconv"

	"github.com/zclconf/go-cty/cty"
)

// FeatureFlags represents a list of feature flags.
type FeatureFlags []*FeatureFlag

// FeatureFlag feature flags struct.
type FeatureFlag struct {
	Default *cty.Value `cty:"default" hcl:"default,attr"`
	Name    string     `cty:"name"    hcl:",label"`
}

// ctyFeatureFlag struct used to pass FeatureFlag to cty.Value.
type ctyFeatureFlag struct {
	Value cty.Value `cty:"value"`
	Name  string    `cty:"name"`
}

// DeepMerge merges the source FeatureFlag into the target FeatureFlag. The defaults merge the way one attribute of
// `inputs` does under the deep merge strategy: two maps merge key by key, two lists append, and otherwise a source
// default that is not a list replaces the target's.
//
// Returns an error when the source default is a list and the target default is not, as the merge of `inputs` does.
func (feature *FeatureFlag) DeepMerge(source *FeatureFlag) error {
	if source.Name != "" {
		feature.Name = source.Name
	}

	if source.Default == nil {
		return nil
	}

	if feature.Default == nil {
		feature.Default = source.Default
		return nil
	}

	// deepMergeCtyMaps merges only maps and objects, so each default goes under one shared key.
	const key = "default"

	merged, err := deepMergeCtyMaps(
		cty.ObjectVal(map[string]cty.Value{key: *feature.Default}),
		cty.ObjectVal(map[string]cty.Value{key: *source.Default}),
	)
	if err != nil {
		return err
	}

	feature.Default = new(merged.GetAttr(key))

	return nil
}

// deepMergeFeatureBlocks deep merges feature flags by name.
func deepMergeFeatureBlocks(
	targetFeatureFlags []*FeatureFlag,
	sourceFeatureFlags []*FeatureFlag,
) ([]*FeatureFlag, error) {
	return mergeFeatureBlocks(targetFeatureFlags, sourceFeatureFlags, (*FeatureFlag).DeepMerge)
}

// mergeFeatureBlocks merges feature flags by name using the given merge function.
func mergeFeatureBlocks(
	targetFeatureFlags, sourceFeatureFlags []*FeatureFlag,
	mergeFlag func(*FeatureFlag, *FeatureFlag) error,
) ([]*FeatureFlag, error) {
	if sourceFeatureFlags == nil && targetFeatureFlags == nil {
		return nil, nil
	}

	keys := make([]string, 0, len(targetFeatureFlags))

	featureBlocks := make(map[string]*FeatureFlag)

	for _, flag := range targetFeatureFlags {
		featureBlocks[flag.Name] = flag
		keys = append(keys, flag.Name)
	}

	for _, flag := range sourceFeatureFlags {
		sameKeyDep, hasSameKey := featureBlocks[flag.Name]
		if hasSameKey {
			sameKeyFlagPtr := sameKeyDep
			if err := mergeFlag(sameKeyFlagPtr, flag); err != nil {
				return nil, err
			}

			featureBlocks[flag.Name] = sameKeyFlagPtr
		} else {
			featureBlocks[flag.Name] = flag
			keys = append(keys, flag.Name)
		}
	}

	combinedFlags := make([]*FeatureFlag, 0, len(keys))
	for _, key := range keys {
		combinedFlags = append(combinedFlags, featureBlocks[key])
	}

	return combinedFlags, nil
}

// DefaultAsString returns the default value of the feature flag as a string.
func (feature *FeatureFlag) DefaultAsString() (string, error) {
	if feature.Default == nil {
		return "", nil
	}

	if feature.Default.Type() == cty.String {
		return feature.Default.AsString(), nil
	}

	return CtyValueAsString(*feature.Default)
}

// flagToCtyValue converts a generic flag value to cty.Value.
func flagToCtyValue(name string, value any) (cty.Value, error) {
	ctyValue, err := GoTypeToCty(value)
	if err != nil {
		return cty.NilVal, err
	}

	ctyFlag := ctyFeatureFlag{
		Name:  name,
		Value: ctyValue,
	}

	return GoTypeToCty(ctyFlag)
}

// flagToTypedCtyValue converts a flag to a cty.Value using the provided cty.Type.
func flagToTypedCtyValue(name string, ctyType cty.Type, value any) (cty.Value, error) {
	var flagValue = value
	if ctyType == cty.Bool {
		// convert value to boolean even if it is string
		parsedValue, err := strconv.ParseBool(fmt.Sprintf("%v", flagValue))
		if err != nil {
			return cty.NilVal, err
		}

		flagValue = parsedValue
	}

	ctyOut, err := GoTypeToCty(flagValue)
	if err != nil {
		return cty.NilVal, err
	}

	ctyFlag := ctyFeatureFlag{
		Name:  name,
		Value: ctyOut,
	}

	return GoTypeToCty(ctyFlag)
}
