package chain

import "testing"

// H10-R28-01: FormatEpisodesRange 严禁将 >3 段稀疏集号折叠成虚假连续区间。
func TestBatch7C_R28_01_FormatEpisodesRangeExactSparseSegments(t *testing.T) {
	cases := []struct {
		name string
		eps  []int
		want string
	}{
		{"empty", nil, ""},
		{"single", []int{8}, "E08"},
		{"continuous", []int{1, 2, 3, 4}, "E01-E04"},
		{"three_sparse", []int{1, 3, 5}, "E01,E03,E05"},
		{"four_sparse_no_collapse", []int{7, 1, 5, 3, 3}, "E01,E03,E05,E07"},
		{"mixed_continuous_and_sparse", []int{1, 2, 3, 5, 7, 8, 10, 12}, "E01-E03,E05,E07-E08,E10,E12"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatEpisodesRange(tc.eps); got != tc.want {
				t.Fatalf("FormatEpisodesRange(%v) = %q, want %q", tc.eps, got, tc.want)
			}
		})
	}
}
