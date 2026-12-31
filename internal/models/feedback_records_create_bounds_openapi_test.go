package models

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// openAPICreateBoundsSpec is the slice of openapi.yaml naming the single-create body's bounds.
type openAPICreateBoundsSpec struct {
	Components struct {
		Schemas map[string]struct {
			Properties map[string]struct {
				MinLength *int     `yaml:"minLength"`
				MaxLength *int     `yaml:"maxLength"`
				Minimum   *float64 `yaml:"minimum"`
				Maximum   *float64 `yaml:"maximum"`
			} `yaml:"properties"`
		} `yaml:"schemas"`
	} `yaml:"components"`
}

// TestOpenAPICreateBoundsMatchModel keeps every length and range bound of a create in step with
// the published contract, both ways: each min/max/gte/lte in the Go validate tags is the spec's
// minLength/maxLength/minimum/maximum, and the spec bounds nothing Go leaves open. Batch create
// inherits the result: its Go item carries these tags (TestBatchCreateItemMatchesCreateRequest) and
// its spec item equals this schema property for property (TestOpenAPIBatchCreateContractMatchesModel).
func TestOpenAPICreateBoundsMatchModel(t *testing.T) {
	t.Parallel()

	var spec openAPICreateBoundsSpec
	loadOpenAPISpec(t, &spec)

	properties := spec.Components.Schemas["CreateFeedbackRecordInputBody"].Properties
	if len(properties) == 0 {
		t.Fatal("CreateFeedbackRecordInputBody has no properties in openapi.yaml; this test would assert nothing")
	}

	for field := range reflect.TypeFor[CreateFeedbackRecordRequest]().Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		tag := field.Tag.Get("validate")

		property, ok := properties[name]
		if !ok {
			t.Fatalf("%s is not documented in CreateFeedbackRecordInputBody", name)
		}

		// field_type is an enum: the enum bounds it, whatever lengths the spec adds.
		if name == "field_type" {
			continue
		}

		params := validateParams(tag)

		assertIntBound(t, name, "maxLength", property.MaxLength, params["max"])

		// required already rejects an empty string, so minLength 1 needs no min=1.
		wantMin := params["min"]
		if wantMin == "" && strings.Contains(tag, "required") && field.Type.Kind() == reflect.String {
			wantMin = "1"
		}

		assertIntBound(t, name, "minLength", property.MinLength, wantMin)
		assertFloatBound(t, name, "minimum", property.Minimum, params["gte"])
		assertFloatBound(t, name, "maximum", property.Maximum, params["lte"])
	}
}

// validateParams returns the parameters of a validate tag's key=value rules.
func validateParams(tag string) map[string]string {
	params := map[string]string{}

	for part := range strings.SplitSeq(tag, ",") {
		if key, value, found := strings.Cut(part, "="); found {
			params[key] = value
		}
	}

	return params
}

func assertIntBound(t *testing.T, name, keyword string, spec *int, goValue string) {
	t.Helper()

	switch {
	case spec == nil && goValue == "":
		return
	case spec == nil:
		t.Fatalf("%s: Go bounds it at %s but the spec sets no %s", name, goValue, keyword)
	case goValue == "":
		t.Fatalf("%s: the spec sets %s %d but Go does not enforce it", name, keyword, *spec)
	case strconv.Itoa(*spec) != goValue:
		t.Fatalf("%s: spec %s %d, Go %s", name, keyword, *spec, goValue)
	}
}

func assertFloatBound(t *testing.T, name, keyword string, spec *float64, goValue string) {
	t.Helper()

	if spec == nil && goValue == "" {
		return
	}

	if spec == nil || goValue == "" {
		t.Fatalf("%s: %s is set on one side only (spec %v, Go %q)", name, keyword, spec, goValue)
	}

	parsed, err := strconv.ParseFloat(goValue, 64)
	if err != nil {
		t.Fatalf("%s: Go %s value %q is not a number", name, keyword, goValue)
	}

	if parsed != *spec {
		t.Fatalf("%s: spec %s %v, Go %v", name, keyword, *spec, parsed)
	}
}
