package exportdb

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

type sessionSummaryField struct {
	name      string
	index     int
	omitEmpty bool
}

// sessionSummaryFields describes the JSON keys of SessionSummaryRow in output
// order, so --fields accepts exactly the keys a default export can write.
var sessionSummaryFields = func() []sessionSummaryField {
	t := reflect.TypeFor[SessionSummaryRow]()
	fields := make([]sessionSummaryField, 0, t.NumField())
	for i := range t.NumField() {
		field := t.Field(i)
		name, opts, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "" || name == "-" {
			continue
		}
		fields = append(fields, sessionSummaryField{
			name:  name,
			index: i,
			// Every omitempty field here is a string or pointer, which
			// encodes as empty exactly when it is the zero value.
			omitEmpty: strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero"),
		})
	}
	return fields
}()

var sessionSummaryFieldNames = func() []string {
	names := make([]string, len(sessionSummaryFields))
	for i, field := range sessionSummaryFields {
		names[i] = field.name
	}
	return names
}()

// EncodeSessionSummaryFields writes row as a JSON object holding only fields,
// which must come from ParseSessionExportFields. Each value encodes exactly
// as it does in the full row.
func EncodeSessionSummaryFields(enc *jsontext.Encoder, row *SessionSummaryRow, fields []string) error {
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	value := reflect.ValueOf(row).Elem()
	for _, field := range sessionSummaryFields {
		if !slices.Contains(fields, field.name) {
			continue
		}
		v := value.Field(field.index)
		if field.omitEmpty && v.IsZero() {
			continue
		}
		if err := enc.WriteToken(jsontext.String(field.name)); err != nil {
			return err
		}
		if err := json.MarshalEncode(enc, v.Interface()); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}

// ParseSessionExportFields validates a comma-separated list of session export
// fields and returns them in output order.
func ParseSessionExportFields(list string) ([]string, error) {
	requested := db.SplitCSV(list)
	if len(requested) == 0 {
		return nil, fmt.Errorf("--fields needs at least one of: %s",
			strings.Join(sessionSummaryFieldNames, ", "))
	}
	for _, name := range requested {
		if !slices.Contains(sessionSummaryFieldNames, name) {
			return nil, fmt.Errorf("unknown session export field %q; valid fields: %s",
				name, strings.Join(sessionSummaryFieldNames, ", "))
		}
	}
	fields := make([]string, 0, len(requested))
	for _, name := range sessionSummaryFieldNames {
		if slices.Contains(requested, name) {
			fields = append(fields, name)
		}
	}
	return fields, nil
}

// wants reports whether the export must compute field. Without a field list
// every default field is computed; start_folder and locality still follow
// StartFolders and Locality.
func (o SessionExportOptions) wants(field string) bool {
	return o.Fields == nil || slices.Contains(o.Fields, field)
}

// wantsPlanUsage also covers model_usage: plan usage is what tells a
// plan-billed session's missing usage (null) apart from zero usage.
func (o SessionExportOptions) wantsPlanUsage() bool {
	return o.wants("plan_usage") || o.wants("capture_coverage") || o.wants("model_usage")
}

// wantsProjectRoot requires an explicit field list because paths are local-only.
func (o SessionExportOptions) wantsProjectRoot() bool {
	return slices.Contains(o.Fields, "project_root")
}
