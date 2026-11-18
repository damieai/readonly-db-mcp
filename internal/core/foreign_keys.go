package core

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
)

type ForeignKey struct {
	Name         string             `json:"name"`
	ChildSchema  string             `json:"child_schema"`
	ChildTable   string             `json:"child_table"`
	ParentSchema string             `json:"parent_schema"`
	ParentTable  string             `json:"parent_table"`
	Columns      []ForeignKeyColumn `json:"columns"`
}

type ForeignKeyColumn struct {
	Child  string `json:"child"`
	Parent string `json:"parent"`
}

// ReadForeignKeys consumes complete, privilege-checked catalog rows grouped by
// constraint and sorted by key position. A self-reference appears only once.
func ReadForeignKeys(rows *sql.Rows, allowed, denied map[string]struct{}, maxBytes int) (*[]ForeignKey, error) {
	visible := func(schema, table string) bool {
		schema, table = strings.ToLower(schema), strings.ToLower(table)
		_, inScope := allowed[schema]
		_, deniedName := denied[table]
		_, deniedQualified := denied[schema+"."+table]
		return inScope && !deniedName && !deniedQualified
	}
	keys := make([]ForeignKey, 0)
	var current *ForeignKey
	for rows.Next() {
		var key ForeignKey
		var pair ForeignKeyColumn
		var position int
		if err := rows.Scan(&key.ChildSchema, &key.ChildTable, &key.Name, &key.ParentSchema, &key.ParentTable, &position, &pair.Child, &pair.Parent); err != nil {
			return nil, errors.New("scan foreign key metadata")
		}
		if !visible(key.ChildSchema, key.ChildTable) || !visible(key.ParentSchema, key.ParentTable) {
			continue
		}
		if position == 1 {
			keys = append(keys, key)
			current = &keys[len(keys)-1]
			maxBytes -= len(key.Name) + len(key.ChildSchema) + len(key.ChildTable) + len(key.ParentSchema) + len(key.ParentTable)
		}
		if current == nil || current.ChildSchema != key.ChildSchema || current.ChildTable != key.ChildTable || current.Name != key.Name ||
			current.ParentSchema != key.ParentSchema || current.ParentTable != key.ParentTable || position != len(current.Columns)+1 {
			return nil, errors.New("incomplete foreign key metadata")
		}
		// Bound retained pairs as they arrive. DescribeTable also checks the
		// complete encoded response, including escaping and the other metadata.
		maxBytes -= len(pair.Child) + len(pair.Parent) + len(`{"child":"","parent":""}`)
		if maxBytes < 0 {
			return nil, errors.New("metadata result exceeds configured result-byte limit")
		}
		current.Columns = append(current.Columns, pair)
	}
	if rows.Err() != nil {
		return nil, errors.New("read foreign key metadata")
	}
	return &keys, nil
}

func CloneForeignKeys(keys *[]ForeignKey) *[]ForeignKey {
	if keys == nil {
		return nil
	}
	result := slices.Clone(*keys)
	for i := range result {
		result[i].Columns = slices.Clone(result[i].Columns)
	}
	return &result
}
