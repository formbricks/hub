package models

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestBatchCreateItemMatchesCreateRequest keeps a batch item and a single create in lockstep: the
// item must carry every single-create field except tenant_id, with the same JSON name and the same
// validation tag, so a record is accepted in a batch exactly when it would be accepted on its own.
// A field added to CreateFeedbackRecordRequest and forgotten here fails this test.
func TestBatchCreateItemMatchesCreateRequest(t *testing.T) {
	t.Parallel()

	item := reflect.TypeFor[BatchCreateFeedbackRecordItem]()
	create := reflect.TypeFor[CreateFeedbackRecordRequest]()

	itemFields := make(map[string]reflect.StructField, item.NumField())
	for field := range item.Fields() {
		itemFields[field.Name] = field
	}

	for want := range create.Fields() {
		if want.Name == "TenantID" {
			if _, ok := itemFields["TenantID"]; ok {
				t.Fatal("BatchCreateFeedbackRecordItem must not carry TenantID: the batch sets it once")
			}

			continue
		}

		got, ok := itemFields[want.Name]
		if !ok {
			t.Fatalf("BatchCreateFeedbackRecordItem is missing %s", want.Name)
		}

		// Compare the tag values, not the raw tags: tag alignment padding differs between structs.
		for _, key := range []string{"json", "validate"} {
			if got.Type != want.Type || got.Tag.Get(key) != want.Tag.Get(key) {
				t.Fatalf("%s drifted: item %s %s:%q, create %s %s:%q",
					want.Name, got.Type, key, got.Tag.Get(key), want.Type, key, want.Tag.Get(key))
			}
		}

		delete(itemFields, want.Name)
	}

	if len(itemFields) != 0 {
		t.Fatalf("BatchCreateFeedbackRecordItem has fields a single create lacks: %v", slices.Collect(mapKeys(itemFields)))
	}
}

// TestBatchCreateItemCreateRequestCopiesEveryField proves CreateRequest carries every field over,
// so a field added to both structs cannot be silently dropped on the way to the repository.
func TestBatchCreateItemCreateRequestCopiesEveryField(t *testing.T) {
	t.Parallel()

	var item BatchCreateFeedbackRecordItem

	value := reflect.ValueOf(&item).Elem()
	for structField, field := range value.Fields() {
		fillNonZero(t, field, structField.Name)
	}

	req := item.CreateRequest("tenant-1")

	for field, got := range reflect.ValueOf(req).Fields() {
		name := field.Name
		if name == "TenantID" {
			if req.TenantID != "tenant-1" {
				t.Fatalf("TenantID = %q, want tenant-1", req.TenantID)
			}

			continue
		}

		if !reflect.DeepEqual(got.Interface(), value.FieldByName(name).Interface()) {
			t.Fatalf("CreateRequest did not copy %s", name)
		}
	}
}

type openAPIBatchCreateSpec struct {
	Paths map[string]struct {
		Post struct {
			OperationID string `yaml:"operationId"`
		} `yaml:"post"`
	} `yaml:"paths"`
	Components struct {
		Schemas map[string]struct {
			Required   []string             `yaml:"required"`
			Properties map[string]yaml.Node `yaml:"properties"`
		} `yaml:"schemas"`
	} `yaml:"components"`
}

// TestOpenAPIBatchCreateContractMatchesModel ties the published batch-create contract to the Go
// model: the record cap is the constant the handler enforces, and the item schema is the
// single-create schema without tenant_id, property for property, so the SDK validates a batch item
// exactly as it validates a single create.
func TestOpenAPIBatchCreateContractMatchesModel(t *testing.T) {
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

	var spec openAPIBatchCreateSpec
	if err := yaml.Unmarshal(contents, &spec); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}

	if got := spec.Paths["/v1/feedback-records/batch-create"].Post.OperationID; got != "batch-create-feedback-records" {
		t.Fatalf("operationId = %q, want batch-create-feedback-records", got)
	}

	input := spec.Components.Schemas["BatchCreateFeedbackRecordsInputBody"]
	if !slices.Equal(input.Required, []string{"tenant_id", "records"}) {
		t.Fatalf("input required = %v, want [tenant_id records]", input.Required)
	}

	var records struct {
		MinItems int `yaml:"minItems"`
		MaxItems int `yaml:"maxItems"`
	}

	recordsNode := input.Properties["records"]
	if err := recordsNode.Decode(&records); err != nil {
		t.Fatalf("decode records schema: %v", err)
	}

	field, _ := reflect.TypeFor[BatchCreateFeedbackRecordsRequest]().FieldByName("Records")
	tag := field.Tag.Get("validate")

	if records.MinItems != tagParam(t, tag, "min") || records.MaxItems != tagParam(t, tag, "max") {
		t.Fatalf("records items %d..%d, Go tag %q", records.MinItems, records.MaxItems, tag)
	}

	if records.MaxItems != MaxBatchCreateFeedbackRecords {
		t.Fatalf("records maxItems = %d, MaxBatchCreateFeedbackRecords = %d", records.MaxItems, MaxBatchCreateFeedbackRecords)
	}

	create := spec.Components.Schemas["CreateFeedbackRecordInputBody"]
	item := spec.Components.Schemas["BatchCreateFeedbackRecordItem"]

	wantRequired := slices.DeleteFunc(slices.Clone(create.Required), func(name string) bool { return name == "tenant_id" })
	if !slices.Equal(item.Required, wantRequired) {
		t.Fatalf("item required = %v, want %v", item.Required, wantRequired)
	}

	if _, ok := item.Properties["tenant_id"]; ok {
		t.Fatal("BatchCreateFeedbackRecordItem must not document tenant_id")
	}

	if len(item.Properties) != len(create.Properties)-1 {
		t.Fatalf("item has %d properties, single create has %d (minus tenant_id)", len(item.Properties), len(create.Properties)-1)
	}

	for name, want := range create.Properties {
		if name == "tenant_id" {
			continue
		}

		got, ok := item.Properties[name]
		if !ok {
			t.Fatalf("BatchCreateFeedbackRecordItem is missing %s", name)
		}

		if !reflect.DeepEqual(nodeValue(t, &got), nodeValue(t, &want)) {
			t.Fatalf("item property %s differs from the single-create schema", name)
		}
	}
}

func nodeValue(t *testing.T, node *yaml.Node) any {
	t.Helper()

	var value any
	if err := node.Decode(&value); err != nil {
		t.Fatalf("decode schema node: %v", err)
	}

	return value
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for key := range m {
			if !yield(key) {
				return
			}
		}
	}
}

// fillNonZero sets field to a non-zero value derived from name, so no two fields of one type hold
// the same value and a field swapped in CreateRequest fails the comparison.
func fillNonZero(t *testing.T, field reflect.Value, name string) {
	t.Helper()

	switch field.Kind() { //nolint:exhaustive // Only the kinds a create item carries; the default fails the test.
	case reflect.Pointer:
		field.Set(reflect.New(field.Type().Elem()))
		fillNonZero(t, field.Elem(), name)
	case reflect.String:
		field.SetString(name)
	case reflect.Float64:
		field.SetFloat(float64(len(name)))
	case reflect.Bool:
		field.SetBool(true)
	case reflect.Slice:
		field.Set(reflect.ValueOf([]byte(`{"field":"` + name + `"}`)).Convert(field.Type()))
	case reflect.Struct:
		// time.Time: an instant distinct per field.
		field.Set(reflect.ValueOf(nonZeroTime.Add(time.Duration(len(name)) * time.Hour)).Convert(field.Type()))
	default:
		t.Fatalf("fillNonZero: unhandled kind %s", field.Kind())
	}
}

var nonZeroTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
