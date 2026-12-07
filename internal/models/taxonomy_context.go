package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/formbricks/hub/internal/huberrors"
)

// Context delivery limits bound parsing, storage and provider-facing context.
const (
	TaxonomyContextMaxBodyBytes             = 1 << 20
	TaxonomyContextMaxDocumentBytes         = 262144
	TaxonomyContextMaxSections              = 100
	TaxonomyContextMaxItemsPerSection       = 100
	TaxonomyContextMaxItems                 = 2000
	TaxonomyContextMaxNameCharacters        = 200
	TaxonomyContextMaxDescriptionCharacters = 8000
	TaxonomyContextMaxIDCharacters          = 100
	TaxonomyContextMaxRevision              = 2147483647
)

// KnowledgeGraphContextItem is one context fact, with no resource or credential identity.
type KnowledgeGraphContextItem struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
}

// KnowledgeGraphContextSection groups related context facts.
type KnowledgeGraphContextSection struct {
	KnowledgeGraphContextItem

	Items []KnowledgeGraphContextItem `json:"items"`
}

// KnowledgeGraphContextDocument is the versioned content contract shared with Formbricks.
type KnowledgeGraphContextDocument struct {
	SchemaVersion int                            `json:"schemaVersion"` //nolint:tagliatelle // Versioned Formbricks JSON contract.
	Sections      []KnowledgeGraphContextSection `json:"sections"`
}

// ApplyTaxonomyContextRequest delivers one complete dataset configuration.
type ApplyTaxonomyContextRequest struct {
	TenantID              string                        `json:"tenant_id"              validate:"required,no_null_bytes,min=1,max=255"`
	ConfigurationRevision int64                         `json:"configuration_revision" validate:"required,min=1,max=2147483647"`
	GraphID               string                        `json:"graph_id"               validate:"required,no_null_bytes,min=1,max=255"`
	GraphRevision         int64                         `json:"graph_revision"         validate:"required,min=1,max=2147483647"`
	Document              KnowledgeGraphContextDocument `json:"document"`
}

// TaxonomyAppliedContext always describes one complete configuration; zero means none has arrived.
type TaxonomyAppliedContext struct {
	TenantID              string                        `json:"tenant_id"`
	ConfigurationRevision int64                         `json:"configuration_revision"`
	GraphID               *string                       `json:"graph_id"`
	GraphRevision         int64                         `json:"graph_revision"`
	Document              KnowledgeGraphContextDocument `json:"document"`
	ContentHash           string                        `json:"content_hash"`
	UpdatedAt             *time.Time                    `json:"updated_at"`
}

// CanonicalContent validates the entire document before any write and computes the retry identity.
func (d KnowledgeGraphContextDocument) CanonicalContent() ([]byte, string, error) {
	invalid := func() ([]byte, string, error) {
		return nil, "", huberrors.NewValidationError("document", "invalid Knowledge Graph context format, content IDs or processing limits")
	}
	if d.SchemaVersion != 1 || d.Sections == nil || len(d.Sections) > TaxonomyContextMaxSections {
		return invalid()
	}

	ids := make(map[string]bool)
	totalItems := 0
	validText := func(value string, limit int) bool {
		// Match the source JSON contract's UTF-16 character count, including astral characters.
		return !strings.ContainsRune(value, 0) && len(utf16.Encode([]rune(value))) <= limit
	}

	validItem := func(item KnowledgeGraphContextItem) bool {
		if item.ID == "" || ids[item.ID] || !validText(item.ID, TaxonomyContextMaxIDCharacters) ||
			strings.TrimSpace(item.Name) == "" || !validText(item.Name, TaxonomyContextMaxNameCharacters) ||
			item.Description == nil || !validText(*item.Description, TaxonomyContextMaxDescriptionCharacters) {
			return false
		}

		ids[item.ID] = true

		return true
	}
	for _, section := range d.Sections {
		if !validItem(section.KnowledgeGraphContextItem) || section.Items == nil ||
			len(section.Items) > TaxonomyContextMaxItemsPerSection {
			return invalid()
		}

		totalItems += len(section.Items)
		if totalItems > TaxonomyContextMaxItems {
			return invalid()
		}

		for _, item := range section.Items {
			if !validItem(item) {
				return invalid()
			}
		}
	}

	// Count the UTF-8 JSON content shared with Formbricks, without HTML or JavaScript escapes.
	payload, err := json.Marshal(d, jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false))
	if err != nil {
		return nil, "", fmt.Errorf("encode Knowledge Graph context: %w", err)
	}

	if len(payload) > TaxonomyContextMaxDocumentBytes {
		return invalid()
	}

	hash := sha256.Sum256(payload)

	return payload, hex.EncodeToString(hash[:]), nil
}

// EmptyTaxonomyContext explicitly represents the absence of a successfully delivered snapshot.
func EmptyTaxonomyContext(tenantID string) *TaxonomyAppliedContext {
	document := KnowledgeGraphContextDocument{SchemaVersion: 1, Sections: []KnowledgeGraphContextSection{}}
	_, hash, _ := document.CanonicalContent()

	return &TaxonomyAppliedContext{TenantID: tenantID, Document: document, ContentHash: hash}
}
