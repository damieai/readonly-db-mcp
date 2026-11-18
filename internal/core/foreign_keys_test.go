package core

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestForeignKeyVisibilityAndOrdering(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	catalog := sqlmock.NewRows([]string{"schema", "child", "constraint", "ref_schema", "parent", "position", "from", "to"}).
		AddRow("billing", "orders", "fk", "outside", "parent", 1, "id", "id").
		AddRow("outside", "child", "fk", "billing", "orders", 1, "id", "id").
		AddRow("billing", "hidden", "fk", "billing", "orders", 1, "id", "id").
		AddRow("billing", "orders", "fk", "billing", "SECRET", 1, "id", "id").
		AddRow("billing", "orders", "self", "billing", "orders", 1, "tenant", "tenant").
		AddRow("billing", "orders", "self", "billing", "orders", 2, "parent_id", "id").
		AddRow("other", "orders", "self", "billing", "orders", 1, "ref", "id")
	mock.ExpectQuery("catalog").WillReturnRows(catalog)
	rows, err := db.Query("catalog")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	keys, err := ReadForeignKeys(rows, map[string]struct{}{"billing": {}, "other": {}}, map[string]struct{}{"billing.hidden": {}, "secret": {}}, 8192)
	if err != nil {
		t.Fatal(err)
	}
	if len(*keys) != 2 || len((*keys)[0].Columns) != 2 || (*keys)[0].Columns[1] != (ForeignKeyColumn{"parent_id", "id"}) || (*keys)[1].ChildSchema != "other" {
		t.Fatalf("unexpected keys: %+v", *keys)
	}
	cached := CloneForeignKeys(keys)
	(*keys)[0].Columns[1].Parent = "changed"
	if (*cached)[0].Columns[1].Parent != "id" {
		t.Fatal("cached key columns share caller storage")
	}
}

func TestForeignKeyMetadataFailsWhole(t *testing.T) {
	for _, tc := range []struct {
		name             string
		position, budget int
		rowErr           error
	}{
		{"missing first column", 2, 1024, nil},
		{"over budget", 1, 5, nil},
		{"interrupted", 1, 1024, errors.New("connection lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			catalog := sqlmock.NewRows([]string{"schema", "child", "constraint", "ref_schema", "parent", "position", "from", "to"}).
				AddRow("db", "child", "fk", "db", "parent", tc.position, "child_id", "id")
			if tc.rowErr != nil {
				catalog.RowError(0, tc.rowErr)
			}
			mock.ExpectQuery("catalog").WillReturnRows(catalog)
			rows, err := db.Query("catalog")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			keys, err := ReadForeignKeys(rows, map[string]struct{}{"db": {}}, nil, tc.budget)
			if err == nil || keys != nil {
				t.Fatalf("returned incomplete metadata: %v, %v", keys, err)
			}
		})
	}
}
