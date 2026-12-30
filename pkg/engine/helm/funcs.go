/*
Copyright The Helm Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"dario.cat/mergo"
	"github.com/BurntSushi/toml"
	"github.com/Masterminds/sprig/v3"
	"heckel.io/text/template"
	"sigs.k8s.io/yaml"
)

// notImplementedSentinel is the placeholder string returned by the
// include/tpl/required late-bound function stubs before the engine
// rebinds them per render.
const notImplementedSentinel = "not implemented"

// funcMap returns a mapping of all of the functions that Engine has.
//
// Because some functions are late-bound (e.g. contain context-sensitive
// data), the functions may not all perform identically outside of an Engine
// as they will inside of an Engine.
//
// Known late-bound functions:
//
//   - "include"
//   - "tpl"
//
// These are late-bound in Engine.Render().  The
// version included in the FuncMap is a placeholder.
func funcMap() template.FuncMap {
	funcs := template.FuncMap(sprig.TxtFuncMap())
	// Keep empty lists clearing defaults with mergo 1.1 until Sprig releases #513.
	funcs["mergeOverwrite"] = mergeOverwrite
	funcs["mustMergeOverwrite"] = mustMergeOverwrite
	delete(funcs, "env")
	delete(funcs, "expandenv")

	// Add some extra functionality
	extra := template.FuncMap{
		helmFuncToToml:   toTOML,
		helmFuncToYAML:   toYAML,
		helmFuncFromYAML: fromYAML,
		"fromYamlArray":  fromYAMLArray,
		helmFuncToJSON:   toJSON,
		"fromJson":       fromJSON,
		"fromJsonArray":  fromJSONArray,

		// This is a placeholder for the "include" function, which is
		// late-bound to a template. By declaring it here, we preserve the
		// integrity of the linter.
		helmFuncInclude:  func(string, any) string { return notImplementedSentinel },
		helmFuncTpl:      func(string, any) any { return notImplementedSentinel },
		helmFuncRequired: func(string, any) (any, error) { return notImplementedSentinel, nil },
		// Provide a placeholder for the "lookup" function, which requires a kubernetes
		// connection.
		helmFuncLookup: func(string, string, string, string) (map[string]any, error) {
			return map[string]any{}, nil
		},
	}

	maps.Copy(funcs, extra)

	return funcs
}

// toYAML takes an interface, marshals it to yaml, and returns a string. It will
// always return a string, even on marshal error (empty string).
//
// This is designed to be called from a template.
func toYAML(v any) string {
	data, err := yaml.Marshal(v)
	if err != nil {
		// Swallow errors inside of a template.
		return ""
	}

	return strings.TrimSuffix(string(data), "\n")
}

// fromYAML converts a YAML document into a map[string]interface{}.
//
// This is not a general-purpose YAML parser, and will not parse all valid
// YAML documents. Additionally, because its intended use is within templates
// it tolerates errors. It will insert the returned error message string into
// m["Error"] in the returned map.
func fromYAML(str string) map[string]any {
	m := map[string]any{}

	err := yaml.Unmarshal([]byte(str), &m)
	if err != nil {
		m["Error"] = err.Error()
	}

	return m
}

// fromYAMLArray converts a YAML array into a []interface{}.
//
// This is not a general-purpose YAML parser, and will not parse all valid
// YAML documents. Additionally, because its intended use is within templates
// it tolerates errors. It will insert the returned error message string as
// the first and only item in the returned array.
func fromYAMLArray(str string) []any {
	out := []any{}

	err := yaml.Unmarshal([]byte(str), &out)
	if err != nil {
		out = []any{err.Error()}
	}

	return out
}

// toTOML takes an interface, marshals it to toml, and returns a string. It will
// always return a string, even on marshal error (empty string).
//
// This is designed to be called from a template.
func toTOML(v any) string {
	b := bytes.NewBuffer(nil)
	e := toml.NewEncoder(b)

	err := e.Encode(v)
	if err != nil {
		return err.Error()
	}

	return b.String()
}

// toJSON takes an interface, marshals it to json, and returns a string. It will
// always return a string, even on marshal error (empty string).
//
// This is designed to be called from a template.
func toJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		// Swallow errors inside of a template.
		return ""
	}

	return string(data)
}

// fromJSON converts a JSON document into a map[string]interface{}.
//
// This is not a general-purpose JSON parser, and will not parse all valid
// JSON documents. Additionally, because its intended use is within templates
// it tolerates errors. It will insert the returned error message string into
// m["Error"] in the returned map.
func fromJSON(str string) map[string]any {
	m := make(map[string]any)

	err := json.Unmarshal([]byte(str), &m)
	if err != nil {
		m["Error"] = err.Error()
	}

	return m
}

// fromJSONArray converts a JSON array into a []interface{}.
//
// This is not a general-purpose JSON parser, and will not parse all valid
// JSON documents. Additionally, because its intended use is within templates
// it tolerates errors. It will insert the returned error message string as
// the first and only item in the returned array.
func fromJSONArray(str string) []any {
	out := []any{}

	err := json.Unmarshal([]byte(str), &out)
	if err != nil {
		out = []any{err.Error()}
	}

	return out
}

func mustMergeOverwrite(dst map[string]any, sources ...map[string]any) (any, error) {
	for _, src := range sources {
		if err := mergo.Merge(&dst, src, mergo.WithOverride, mergo.WithOverrideEmptySlice); err != nil {
			return nil, fmt.Errorf("merging template values: %w", err)
		}
	}

	return dst, nil
}

func mergeOverwrite(dst map[string]any, sources ...map[string]any) any {
	result, err := mustMergeOverwrite(dst, sources...)
	if err != nil {
		return ""
	}

	return result
}
