package domain

import "testing"

func TestSeederHealthTier(t *testing.T) {
	cases := []struct {
		name string
		tor  TorrentInfo
		want int
	}{
		{name: "多做种健康资源", tor: TorrentInfo{Seeders: 24, SeedersKnown: true}, want: 2},
		{name: "双做种健康边界", tor: TorrentInfo{Seeders: 2, SeedersKnown: true}, want: 2},
		{name: "1保种孤种排后", tor: TorrentInfo{Seeders: 1, SeedersKnown: true}, want: 1},
		{name: "未显式标known但seeders为1仍判孤种", tor: TorrentInfo{Seeders: 1}, want: 1},
		{name: "确凿断种0做种最低", tor: TorrentInfo{Seeders: 0, SeedersKnown: true}, want: 0},
		{name: "存在peers但0做种判断种", tor: TorrentInfo{Seeders: 0, Peers: 3}, want: 0},
		{name: "存在grabs但0做种判断种", tor: TorrentInfo{Seeders: 0, Grabs: 50}, want: 0},
		{name: "普通RSS未上报做种数不误杀", tor: TorrentInfo{Seeders: 0, SeedersKnown: false, Peers: 0, Grabs: 0}, want: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SeederHealthTier(tc.tor); got != tc.want {
				t.Fatalf("SeederHealthTier(%+v) = %d, want %d", tc.tor, got, tc.want)
			}
		})
	}
}
