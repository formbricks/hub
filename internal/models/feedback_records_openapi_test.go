package models

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type openAPINumberBounds struct {
	Components struct {
		Schemas map[string]struct {
			Properties map[string]struct {
				Minimum *float64 `yaml:"minimum"`
				Maximum *float64 `yaml:"maximum"`
			} `yaml:"properties"`
		} `yaml:"schemas"`
	} `yaml:"components"`
}

// TestOpenAPIValueNumberBoundsMatchTheValidateTag pins value_number's documented minimum/maximum to
// the validate tag the server enforces. ENG-2276 was the two drifting apart: the spec documented
// ±1e15 while the request structs had no bound, so the Hub stored values the spec called invalid.
func TestOpenAPIValueNumberBoundsMatchTheValidateTag(t *testing.T) {
	t.Parallel()

	var spec openAPINumberBounds
	loadOpenAPISpec(t, &spec)

	cases := map[string]reflect.Type{
		"CreateFeedbackRecordInputBody": reflect.TypeFor[CreateFeedbackRecordRequest](),
		"UpdateFeedbackRecordInputBody": reflect.TypeFor[UpdateFeedbackRecordRequest](),
	}

	for schema, structType := range cases {
		property, documented := spec.Components.Schemas[schema].Properties["value_number"]
		if !documented || property.Minimum == nil || property.Maximum == nil {
			t.Errorf("%s.value_number has no minimum/maximum in openapi.yaml", schema)

			continue
		}

		field, ok := structType.FieldByName("ValueNumber")
		if !ok {
			t.Fatalf("%s has no ValueNumber field", structType.Name())
		}

		tag := field.Tag.Get("validate")
		gte, lte := validateNumberBounds(t, tag)

		if gte == nil || *gte != *property.Minimum {
			t.Errorf("%s.ValueNumber validate tag %q: gte does not match openapi.yaml %s.value_number minimum %g",
				structType.Name(), tag, schema, *property.Minimum)
		}

		if lte == nil || *lte != *property.Maximum {
			t.Errorf("%s.ValueNumber validate tag %q: lte does not match openapi.yaml %s.value_number maximum %g",
				structType.Name(), tag, schema, *property.Maximum)
		}
	}
}

// validateNumberBounds returns the gte and lte values of a validate tag, nil where a rule is absent.
func validateNumberBounds(t *testing.T, tag string) (gte, lte *float64) {
	t.Helper()

	for rule := range strings.SplitSeq(tag, ",") {
		name, raw, found := strings.Cut(rule, "=")
		if !found || (name != "gte" && name != "lte") {
			continue
		}

		value, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			t.Fatalf("validate tag %q: %s is not a number: %v", tag, rule, err)
		}

		if name == "gte" {
			gte = &value
		} else {
			lte = &value
		}
	}

	return gte, lte
}

type openAPIPropertyShapes struct {
	Components struct {
		Schemas map[string]struct {
			Properties map[string]struct {
				Type      any  `yaml:"type"`
				MinLength *int `yaml:"minLength"`
			} `yaml:"properties"`
		} `yaml:"schemas"`
	} `yaml:"components"`
}

// TestOpenAPIUpdateNullabilityMatchesTheRequestStruct pins the update body's documented null
// semantics to the struct the server decodes (ENG-8151): a property the spec types as nullable must
// be an Optional (null clears it), and an Optional must be documented as nullable — otherwise the
// generated SDK either cannot send the clear or sends a null the server silently reads as "omitted".
// minLength: 1 must likewise match the min=1 rule that rejects "".
func TestOpenAPIUpdateNullabilityMatchesTheRequestStruct(t *testing.T) {
	t.Parallel()

	var spec openAPIPropertyShapes
	loadOpenAPISpec(t, &spec)

	checkNullabilityParity(t, spec, "UpdateFeedbackRecordInputBody", reflect.TypeFor[UpdateFeedbackRecordRequest](), true)
	checkNullabilityParity(t, spec, "CreateFeedbackRecordInputBody", reflect.TypeFor[CreateFeedbackRecordRequest](), false)
}

func checkNullabilityParity(t *testing.T, spec openAPIPropertyShapes, schema string, structType reflect.Type, checkNullable bool) {
	t.Helper()

	properties := spec.Components.Schemas[schema].Properties
	if len(properties) == 0 {
		t.Fatalf("openapi.yaml has no %s properties", schema)
	}

	for field := range structType.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}

		property, documented := properties[name]
		if !documented {
			continue // documented-member coverage is pinned elsewhere; this test is about shape only
		}

		if checkNullable {
			nullable := typeAllowsNull(property.Type)
			optional := strings.HasPrefix(field.Type.Name(), "Optional[")

			// metadata is a json.RawMessage whose null is stored as JSON null, not an Optional.
			if nullable != optional && name != "metadata" {
				t.Errorf("%s.%s: openapi nullable=%v but %s.%s is Optional=%v",
					schema, name, nullable, structType.Name(), field.Name, optional)
			}
		}

		// Plain string members are required ones, where `required` already rejects "" whatever the
		// min rule says; the parity that matters is on the optional members.
		if field.Type.Kind() == reflect.String {
			continue
		}

		requiresNonEmpty := slices.Contains(strings.Split(field.Tag.Get("validate"), ","), "min=1")
		documentsNonEmpty := property.MinLength != nil && *property.MinLength >= 1

		if requiresNonEmpty != documentsNonEmpty {
			t.Errorf("%s.%s: openapi minLength>=1 is %v but %s.%s validate has min=1 is %v",
				schema, name, documentsNonEmpty, structType.Name(), field.Name, requiresNonEmpty)
		}
	}
}

// typeAllowsNull reports whether an OpenAPI 3.1 `type` (a string or a list of strings) includes null.
func typeAllowsNull(typ any) bool {
	list, ok := typ.([]any)
	if !ok {
		return typ == "null"
	}

	return slices.Contains(list, any("null"))
}
