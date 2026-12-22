package nuverserestore

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
)

// GenerateSuiteStructures converts a StructTool/Avro schema into the light
// suite structure format: the names of the columns, without their types.
func GenerateSuiteStructures(schemaJSON []byte) (map[string][]any, error) {
	lists, _, err := parseSuiteSchema(schemaJSON)
	if err != nil {
		return nil, err
	}
	structures := make(map[string][]any, len(lists))
	for name, rec := range lists {
		structures[name] = rec.structure()
	}
	return structures, nil
}

func (rec *recordDef) structure() []any {
	defs := make([]any, 0, len(rec.fields))
	for _, field := range rec.fields {
		if field.Children != nil {
			defs = append(defs, []any{field.Key, field.Children.structure()})
			continue
		}
		defs = append(defs, field.Key)
	}
	return defs
}

// parseSuiteSchema returns the fields that hold lists of records, and the names
// of the records whose integer keys are of no use as positions.
func parseSuiteSchema(schemaJSON []byte) (map[string]*recordDef, []string, error) {
	var raw any
	if err := json.UnmarshalRead(bytes.NewReader(schemaJSON), &raw, jsonvalue.Numbers); err != nil {
		return nil, nil, fmt.Errorf("parse schema json: %w", err)
	}

	g := schemaGenerator{
		namedRecords: make(map[string]map[string]any),
		broken:       make(map[string]bool),
	}
	g.collectNamedRecords(raw)

	lists := make(map[string]*recordDef)
	g.collectTopLevelLists(raw, lists)
	return lists, slices.Sorted(maps.Keys(g.broken)), nil
}

// MarshalSuiteStructures renders generated definitions in deterministic JSON.
func MarshalSuiteStructures(structures map[string][]any) ([]byte, error) {
	keys := make([]string, 0, len(structures))
	for key := range structures {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var b bytes.Buffer
	b.WriteString("{\n")
	for i, key := range keys {
		if i > 0 {
			b.WriteString(",\n")
		}
		keyJSON, _ := json.Marshal(key)
		valJSON, err := json.Marshal(structures[key], jsontext.WithIndentPrefix("    "), jsontext.WithIndent("    "), json.Deterministic(true))
		if err != nil {
			return nil, fmt.Errorf("marshal structure %s: %w", key, err)
		}
		b.WriteString("    ")
		b.Write(keyJSON)
		b.WriteString(": ")
		b.Write(valJSON)
	}
	b.WriteString("\n}\n")
	return b.Bytes(), nil
}

type schemaGenerator struct {
	namedRecords map[string]map[string]any
	broken       map[string]bool
}

func (g *schemaGenerator) collectNamedRecords(raw any) {
	switch v := raw.(type) {
	case map[string]any:
		if isRecord(v) {
			if name, ok := stringValue(v["name"]); ok && name != "" {
				g.namedRecords[name] = v
			}
		}
		for _, child := range v {
			g.collectNamedRecords(child)
		}
	case []any:
		for _, child := range v {
			g.collectNamedRecords(child)
		}
	}
}

func (g *schemaGenerator) collectTopLevelLists(raw any, lists map[string]*recordDef) {
	switch v := raw.(type) {
	case map[string]any:
		if isRecord(v) {
			g.collectRecordFields(v, lists)
			return
		}
		if fieldsRaw, ok := v["fields"]; ok {
			g.collectTopLevelLists(fieldsRaw, lists)
			return
		}
		for _, child := range v {
			g.collectTopLevelLists(child, lists)
		}
	case []any:
		for _, child := range v {
			g.collectTopLevelLists(child, lists)
		}
	}
}

func (g *schemaGenerator) collectRecordFields(record map[string]any, lists map[string]*recordDef) {
	for _, field := range sortedFields(record["fields"]) {
		name, ok := stringValue(field["name"])
		if !ok || name == "" {
			continue
		}
		itemRecord := g.arrayItemRecord(field["type"])
		if itemRecord == nil {
			continue
		}
		if rec := g.recordDef(itemRecord); len(rec.fields) > 0 {
			lists[name] = rec
		}
	}
}

// recordDef reads one record. Its integer keys are the positions of its columns
// if they are 0, 1, 2 and so on. If they are not, something is missing and the
// record is broken; one without integer keys is not sent as an array at all.
func (g *schemaGenerator) recordDef(record map[string]any) *recordDef {
	fields := sortedFields(record["fields"])
	rec := &recordDef{positional: true, fields: make([]fieldDef, 0, len(fields))}
	integerKeys := false
	for _, field := range fields {
		key, isInteger := msgpackKey(field)
		integerKeys = integerKeys || isInteger
		name, ok := stringValue(field["name"])
		if !ok || name == "" {
			continue
		}
		if !isInteger || key != len(rec.fields) {
			rec.positional = false
		}
		def := fieldDef{Key: name, Type: g.columnType(field["type"])}
		if child := g.arrayItemRecord(field["type"]); child != nil {
			def.Children = g.recordDef(child)
		}
		rec.fields = append(rec.fields, def)
	}
	if len(rec.fields) == 0 {
		rec.positional = false // its rows would become empty maps
	}
	if integerKeys && !rec.positional {
		name, _ := stringValue(record["name"])
		g.broken[name] = true
	}
	return rec
}

// columnType returns a type without a kind for everything that no value can be
// checked against, such as a union of several types.
func (g *schemaGenerator) columnType(raw any) columnType {
	if union, ok := raw.([]any); ok {
		members := slices.DeleteFunc(slices.Clone(union), func(member any) bool { return member == "null" })
		if len(members) != 1 {
			return columnType{}
		}
		raw = members[0]
	}
	if g.recordFromType(raw) != nil {
		return columnType{kind: recordColumn}
	}
	if named, ok := raw.(map[string]any); ok {
		if named["type"] == "array" {
			items := g.columnType(named["items"])
			return columnType{kind: listColumn, items: &items}
		}
		raw = named["type"]
	}
	switch raw {
	case "int", "long":
		return columnType{kind: integerColumn}
	case "float", "double":
		return columnType{kind: numberColumn}
	case "string":
		return columnType{kind: stringColumn}
	case "boolean":
		return columnType{kind: booleanColumn}
	}
	return columnType{}
}

func (g *schemaGenerator) arrayItemRecord(rawType any) map[string]any {
	t := unwrapNullable(rawType)
	typeMap, ok := t.(map[string]any)
	if !ok {
		return nil
	}

	if typ, _ := stringValue(typeMap["type"]); typ == "array" {
		return g.recordFromType(typeMap["items"])
	}
	return nil
}

func (g *schemaGenerator) recordFromType(raw any) map[string]any {
	raw = unwrapNullable(raw)
	switch v := raw.(type) {
	case map[string]any:
		if isRecord(v) {
			return v
		}
		if typ, ok := stringValue(v["type"]); ok {
			return g.recordFromType(typ)
		}
	case string:
		if record, ok := g.namedRecords[v]; ok {
			return record
		}
		if i := strings.LastIndex(v, "."); i >= 0 {
			return g.namedRecords[v[i+1:]]
		}
	}
	return nil
}

func sortedFields(raw any) []map[string]any {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}

	fields := make([]map[string]any, 0, len(arr))
	for _, elem := range arr {
		field, ok := elem.(map[string]any)
		if ok {
			fields = append(fields, field)
		}
	}
	sort.SliceStable(fields, func(i, j int) bool {
		ki, hasI := msgpackKey(fields[i])
		kj, hasJ := msgpackKey(fields[j])
		if hasI && hasJ && ki != kj {
			return ki < kj
		}
		if hasI != hasJ {
			return hasI
		}
		ni, _ := stringValue(fields[i]["name"])
		nj, _ := stringValue(fields[j]["name"])
		return ni < nj
	})
	return fields
}

func msgpackKey(field map[string]any) (int, bool) {
	for _, key := range []string{"msgpack_key", "msgpackKey"} {
		raw, ok := field[key]
		if !ok {
			continue
		}
		switch v := raw.(type) {
		case jsonvalue.Number:
			n, err := v.Int64()
			return int(n), err == nil
		case float64:
			return int(v), true
		case string:
			n, err := strconv.Atoi(v)
			return n, err == nil
		}
	}
	return 0, false
}

func unwrapNullable(raw any) any {
	arr, ok := raw.([]any)
	if !ok {
		return raw
	}
	for _, elem := range arr {
		if s, ok := elem.(string); ok && s == "null" {
			continue
		}
		return elem
	}
	return raw
}

func isRecord(v map[string]any) bool {
	typ, ok := stringValue(v["type"])
	return ok && typ == "record"
}

func stringValue(raw any) (string, bool) {
	s, ok := raw.(string)
	return s, ok
}
