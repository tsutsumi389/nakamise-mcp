package api

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// Schema は、m の JSON Schema を作る。項目の説明には、定義に書かれたコメントを使う。
func Schema(m protoreflect.MessageDescriptor) (map[string]any, error) { return schemaOf(m, nil) }

func schemaOf(m protoreflect.MessageDescriptor, parents []protoreflect.FullName) (map[string]any, error) {
	if slices.Contains(parents, m.FullName()) {
		return nil, fmt.Errorf("api: %s は自分自身を含むので、道具の入力に使えません", m.FullName())
	}
	parents = append(slices.Clone(parents), m.FullName())
	properties := map[string]any{}
	for i := range m.Fields().Len() {
		f := m.Fields().Get(i)
		s, err := fieldSchema(f, parents)
		if err != nil {
			return nil, err
		}
		notes := []string{}
		for _, n := range []any{Comment(f), s["description"]} {
			if n, _ := n.(string); n != "" {
				notes = append(notes, n)
			}
		}
		if f.IsList() {
			delete(s, "description")
			s = map[string]any{"type": "array", "items": s}
		}
		if len(notes) > 0 {
			s["description"] = strings.Join(notes, "\n")
		}
		properties[string(f.Name())] = s
	}
	return map[string]any{"type": "object", "properties": properties, "additionalProperties": false}, nil
}

func fieldSchema(f protoreflect.FieldDescriptor, parents []protoreflect.FullName) (map[string]any, error) {
	switch {
	case f.IsMap():
	case f.Kind() == protoreflect.StringKind:
		return map[string]any{"type": "string"}, nil
	case f.Kind() == protoreflect.BoolKind:
		return map[string]any{"type": "boolean"}, nil
	case f.Kind() == protoreflect.Int64Kind || f.Kind() == protoreflect.Int32Kind:
		return map[string]any{"type": "integer"}, nil
	case f.Kind() == protoreflect.EnumKind:
		return enumSchema(f.Enum()), nil
	case f.Kind() == protoreflect.MessageKind && f.Message().FullName() == "google.protobuf.Timestamp":
		return map[string]any{"type": "string", "format": "date-time"}, nil
	case f.Kind() == protoreflect.MessageKind:
		s, err := schemaOf(f.Message(), parents)
		if err != nil {
			return nil, err
		}
		s["description"] = Comment(f.Message())
		return s, nil
	}
	return nil, fmt.Errorf("api: %s の型 %s を JSON Schema にできません", f.FullName(), f.Kind())
}

func enumSchema(e protoreflect.EnumDescriptor) map[string]any {
	names, notes := []string{}, []string{}
	for i := range e.Values().Len() {
		v := e.Values().Get(i)
		names = append(names, string(v.Name()))
		if c := Comment(v); c != "" {
			notes = append(notes, string(v.Name())+": "+c)
		}
	}
	return map[string]any{"type": "string", "enum": names, "description": strings.Join(notes, "\n")}
}

// Comment は、定義に書かれたコメントを返す。
func Comment(d protoreflect.Descriptor) string {
	lines := strings.Split(d.ParentFile().SourceLocations().ByDescriptor(d).LeadingComments, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
