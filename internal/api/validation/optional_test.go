package validation

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

// TestValidateStructUnwrapsOptional pins that an RFC 7396 Optional member is validated by its value
// (ENG-8151): absent and explicit null skip the rules (`omitnil`), and a present value meets the
// same tags a *T would — including min=1, which rejects "" with a reason that says what to send.
func TestValidateStructUnwrapsOptional(t *testing.T) {
	t.Parallel()

	type request struct {
		ID     models.Optional[string]    `json:"id"     validate:"omitnil,no_null_bytes,min=1,max=5"`
		Number models.Optional[float64]   `json:"number" validate:"omitnil,gte=-1,lte=1"`
		Flag   models.Optional[bool]      `json:"flag"`
		When   models.Optional[time.Time] `json:"when"`
	}

	valid := map[string]request{
		"all absent": {},
		"all null": {
			ID: models.OptionalNull[string](), Number: models.OptionalNull[float64](),
			Flag: models.OptionalNull[bool](), When: models.OptionalNull[time.Time](),
		},
		"all set in range": {
			ID: models.OptionalOf("abc"), Number: models.OptionalOf(0.5),
			Flag: models.OptionalOf(false), When: models.OptionalOf(time.Now()),
		},
	}

	for name, req := range valid {
		t.Run(name+" passes", func(t *testing.T) {
			t.Parallel()
			require.NoError(t, ValidateStruct(req))
		})
	}

	invalid := []struct {
		name   string
		req    request
		field  string
		reason string
	}{
		{"empty string", request{ID: models.OptionalOf("")}, "id", emptyStringReason},
		{"too long", request{ID: models.OptionalOf(strings.Repeat("a", 6))}, "id", "must be at most 5"},
		{"null byte", request{ID: models.OptionalOf("a\x00")}, "id", ""},
		{"out of range", request{Number: models.OptionalOf(2.0)}, "number", "must be less than or equal to 1"},
	}

	for _, testCase := range invalid {
		t.Run(testCase.name+" fails", func(t *testing.T) {
			t.Parallel()

			err := ValidateStruct(testCase.req)
			require.ErrorIs(t, err, ErrValidationFailed)

			var validationErrors validator.ValidationErrors
			require.ErrorAs(t, err, &validationErrors)
			require.Len(t, validationErrors, 1)
			assert.Equal(t, testCase.field, FieldPath(validationErrors[0]))

			if testCase.reason != "" {
				assert.Equal(t, testCase.reason, FormatFieldError(validationErrors[0]))
			}
		})
	}
}

// TestEveryRequestOptionalIsRegistered fails when a JSON request struct uses a models.Optional
// instantiation that optionalTypes does not register: the validator would then treat it as a plain
// struct and panic on a value rule such as min instead of validating the value.
func TestEveryRequestOptionalIsRegistered(t *testing.T) {
	t.Parallel()

	registered := make(map[reflect.Type]bool, len(optionalTypes))
	for _, optional := range optionalTypes {
		registered[reflect.TypeOf(optional)] = true
	}

	// Every JSON request struct decoded by a handler belongs here: add a new one when it is created.
	requests := []reflect.Type{
		reflect.TypeFor[models.CreateFeedbackRecordRequest](),
		reflect.TypeFor[models.UpdateFeedbackRecordRequest](),
		reflect.TypeFor[models.UpdateTenantSettingsRequest](),
		reflect.TypeFor[models.PatchTenantSettingsRequest](),
	}

	for _, request := range requests {
		for field := range request.Fields() {
			if field.Type.PkgPath() == reflect.TypeFor[models.Optional[bool]]().PkgPath() &&
				strings.HasPrefix(field.Type.Name(), "Optional[") && !registered[field.Type] {
				t.Errorf("%s.%s is %s, which optionalTypes does not register", request.Name(), field.Name, field.Type)
			}
		}
	}
}
