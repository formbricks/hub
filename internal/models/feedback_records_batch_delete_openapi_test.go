package models

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type openAPIBatchDeleteSpec struct {
	Paths map[string]struct {
		Post struct {
			OperationID string `yaml:"operationId"`
		} `yaml:"post"`
	} `yaml:"paths"`
	Components struct {
		Schemas map[string]struct {
			Required   []string `yaml:"required"`
			Properties map[string]struct {
				MinLength   *int  `yaml:"minLength"`
				MaxLength   *int  `yaml:"maxLength"`
				MinItems    *int  `yaml:"minItems"`
				MaxItems    *int  `yaml:"maxItems"`
				UniqueItems *bool `yaml:"uniqueItems"`
			} `yaml:"properties"`
		} `yaml:"schemas"`
	} `yaml:"components"`
}

// TestOpenAPIBatchDeleteContractMatchesModel keeps the published batch-delete contract tied to the
// Go request model, the way the filter-cap tests tie the list filters to their struct tags. The
// request cap and uniqueness rule are enforced by both the handler and the spec; a drift would
// either document an unbounded delete or let the SDK validate less than the API accepts.
func TestOpenAPIBatchDeleteContractMatchesModel(t *testing.T) {
	t.Parallel()

	_, filename, _, callerOK := runtime.Caller(0)
	if !callerOK {
		t.Fatal("cannot resolve this test file's path")
	}

	// #nosec G304 -- the repository-local spec path is derived from this test file's location.
	contents, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "..", "..", "openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi.yaml: %v", err)
	}

	var spec openAPIBatchDeleteSpec
	if err := yaml.Unmarshal(contents, &spec); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}

	operation, found := spec.Paths["/v1/feedback-records/batch-delete"]
	if !found {
		t.Fatal("openapi.yaml does not document /v1/feedback-records/batch-delete")
	}

	if operation.Post.OperationID != "batch-delete-feedback-records" {
		t.Fatalf("operationId = %q, want batch-delete-feedback-records", operation.Post.OperationID)
	}

	input, found := spec.Components.Schemas["BatchDeleteFeedbackRecordsInputBody"]
	if !found {
		t.Fatal("openapi.yaml does not define BatchDeleteFeedbackRecordsInputBody")
	}

	if !slices.Equal(input.Required, []string{"tenant_id", "ids"}) {
		t.Fatalf("input required = %v, want [tenant_id ids]", input.Required)
	}

	requestType := reflect.TypeFor[BatchDeleteFeedbackRecordsRequest]()

	tenantField, tenantFound := requestType.FieldByName("TenantID")
	if !tenantFound {
		t.Fatal("BatchDeleteFeedbackRecordsRequest has no TenantID field")
	}

	idsField, idsFound := requestType.FieldByName("IDs")
	if !idsFound {
		t.Fatal("BatchDeleteFeedbackRecordsRequest has no IDs field")
	}

	tenantTag := tenantField.Tag.Get("validate")
	idsTag := idsField.Tag.Get("validate")

	assertTagMatchesSpecInt(t, tenantTag, "max", input.Properties["tenant_id"].MaxLength)

	if input.Properties["tenant_id"].MinLength == nil || *input.Properties["tenant_id"].MinLength != 1 {
		t.Fatal("tenant_id minLength must be 1 in openapi.yaml")
	}

	assertTagMatchesSpecInt(t, idsTag, "min", input.Properties["ids"].MinItems)
	assertTagMatchesSpecInt(t, idsTag, "max", input.Properties["ids"].MaxItems)

	if !strings.Contains(","+idsTag+",", ",unique,") {
		t.Fatalf("ids validate tag %q does not enforce uniqueness", idsTag)
	}

	if input.Properties["ids"].UniqueItems == nil || !*input.Properties["ids"].UniqueItems {
		t.Fatal("ids uniqueItems must be true in openapi.yaml")
	}

	output, found := spec.Components.Schemas["BatchDeleteFeedbackRecordsOutputBody"]
	if !found {
		t.Fatal("openapi.yaml does not define BatchDeleteFeedbackRecordsOutputBody")
	}

	wantOutputFields := []string{"deleted_count", "deleted_ids", "not_deleted_ids", "message"}
	if !slices.Equal(output.Required, wantOutputFields) {
		t.Fatalf("output required = %v, want %v", output.Required, wantOutputFields)
	}
}

func assertTagMatchesSpecInt(t *testing.T, tag, key string, got *int) {
	t.Helper()

	if got == nil {
		t.Fatalf("openapi.yaml is missing %s for the tagged field", key)
	}

	want := tagParam(t, tag, key)
	if *got != want {
		t.Fatalf("openapi.yaml %s = %d, Go tag %q says %d", key, *got, tag, want)
	}
}

func tagParam(t *testing.T, tag, key string) int {
	t.Helper()

	for part := range strings.SplitSeq(tag, ",") {
		name, value, found := strings.Cut(part, "=")
		if found && name == key {
			parsed, err := strconv.Atoi(value)
			if err != nil {
				t.Fatalf("tag %q %s value = %q, want integer", tag, key, value)
			}

			return parsed
		}
	}

	t.Fatalf("tag %q has no %s parameter", tag, key)

	return 0
}
