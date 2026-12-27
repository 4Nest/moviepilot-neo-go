package db

import (
	"database/sql"
	"reflect"
	"testing"
)

func TestIssue408_ParseDBBoolAndJSONSlicesPGCompat(t *testing.T) {
	boolCases := []struct {
		name string
		in   any
		want bool
	}{
		{"nil", nil, false},
		{"bool_true", true, true},
		{"bool_false", false, false},
		{"int64_1", int64(1), true},
		{"int64_0", int64(0), false},
		{"str_t", "t", true},
		{"str_true", "TRUE", true},
		{"str_1", "1", true},
		{"str_0", "0", false},
		{"str_false", "false", false},
		{"bytes_true", []byte("true"), true},
		{"bytes_0", []byte("0"), false},
	}
	for _, tc := range boolCases {
		if got := parseDBBool(tc.in); got != tc.want {
			t.Fatalf("parseDBBool(%s=%#v) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}

	if got := parseJSONInt64Slice(sql.NullString{}); !reflect.DeepEqual(got, []int64{}) {
		t.Fatalf("null sites = %#v, want []int64{}", got)
	}
	if got := parseJSONInt64Slice(sql.NullString{String: `[10, 20]`, Valid: true}); !reflect.DeepEqual(got, []int64{10, 20}) {
		t.Fatalf("valid sites = %#v, want []int64{10, 20}", got)
	}
	if got := parseJSONStringSlice(sql.NullString{}); !reflect.DeepEqual(got, []string{}) {
		t.Fatalf("null filter_groups = %#v, want []string{}", got)
	}
	if got := parseJSONStringSlice(sql.NullString{String: `["A","B"]`, Valid: true}); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("valid filter_groups = %#v, want []string{\"A\", \"B\"}", got)
	}
}
