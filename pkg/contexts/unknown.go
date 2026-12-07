package contexts

// unknown.go keeps the fields this binary does not know. A newer statefs
// or parley may write fields into config.json that this one has never
// heard of (docs/design/identity-home.md section 4, rule 3: version,
// auth, identities, network, ...). Load keeps them beside the known
// fields, and Save writes them back unchanged, so saving a newer file
// loses nothing. It works at two levels: the file itself (Config) and
// each context (Context). A nested block this binary knows (basic_auth,
// surface) is read as that block's type.

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
)

// Unknown is the raw JSON of fields this binary does not know, by name.
type Unknown map[string]json.RawMessage

// contextFields and configFields are Context and Config without their
// JSON methods, so the methods can use the default encoding inside.
type (
	contextFields Context
	configFields  Config
)

// UnmarshalJSON reads the known fields and keeps the rest.
func (x *Context) UnmarshalJSON(raw []byte) error {
	var known contextFields
	if err := json.Unmarshal(raw, &known); err != nil {
		return err
	}

	extra, err := unknownFields(raw, reflect.TypeOf(known))
	if err != nil {
		return err
	}

	known.unknown = extra
	*x = Context(known)
	return nil
}

// MarshalJSON writes the known fields, then the kept ones.
func (x Context) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(contextFields(x))
	if err != nil {
		return nil, err
	}

	return withUnknown(raw, x.unknown)
}

// UnmarshalJSON reads the known fields and keeps the rest.
func (c *Config) UnmarshalJSON(raw []byte) error {
	var known configFields
	if err := json.Unmarshal(raw, &known); err != nil {
		return err
	}

	extra, err := unknownFields(raw, reflect.TypeOf(known))
	if err != nil {
		return err
	}

	known.unknown = extra
	*c = Config(known)
	return nil
}

// MarshalJSON writes the known fields, then the kept ones.
func (c Config) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(configFields(c))
	if err != nil {
		return nil, err
	}

	return withUnknown(raw, c.unknown)
}

// unknownFields answers the members of the JSON object raw that no field
// of struct type t names. nil when there are none.
func unknownFields(raw []byte, t reflect.Type) (Unknown, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, err
	}

	for _, name := range jsonNames(t) {
		delete(all, name)
	}

	if len(all) == 0 {
		return nil, nil
	}

	return all, nil
}

// jsonNames answers the JSON names of t's exported fields.
func jsonNames(t reflect.Type) []string {
	out := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}

		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}

		if name == "" {
			name = f.Name
		}

		out = append(out, name)
	}

	return out
}

// withUnknown appends the kept fields to the JSON object raw, in name
// order, after the known ones. raw keeps its own field order.
func withUnknown(raw []byte, extra Unknown) ([]byte, error) {
	if len(extra) == 0 {
		return raw, nil
	}

	names := make([]string, 0, len(extra))
	for k := range extra {
		names = append(names, k)
	}

	sort.Strings(names)

	var b bytes.Buffer
	b.Write(raw[:len(raw)-1]) // the object without its closing brace
	sep := ","
	if bytes.Equal(bytes.TrimSpace(raw), []byte("{}")) {
		sep = ""
	}

	for _, k := range names {
		key, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}

		b.WriteString(sep)
		b.Write(key)
		b.WriteByte(':')
		b.Write(extra[k])
		sep = ","
	}

	b.WriteByte('}')
	return b.Bytes(), nil
}
