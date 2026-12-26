package downloader

import (
	"reflect"
	"strings"
	"testing"
)

func TestBatch6C_H10R24_02_ExtractTorrentFiles_BEP52V2AndHybrid(t *testing.T) {
	t.Run("pure v2 multi-file with nested subdirectories", func(t *testing.T) {
		raw, err := BencodeEncode(map[string]any{
			"announce": "https://tracker.example.test/announce",
			"info": map[string]any{
				"file tree": map[string]any{
					"Season 01": map[string]any{
						"Show.S01E02.2160p.mkv": map[string]any{
							"": map[string]any{
								"length":      int64(2000),
								"pieces root": strings.Repeat("b", 32),
							},
						},
						"Show.S01E01.2160p.mkv": map[string]any{
							"": map[string]any{
								"length":      int64(1000),
								"pieces root": strings.Repeat("a", 32),
							},
						},
					},
					"README.txt": map[string]any{
						"": map[string]any{
							"length":      int64(64),
							"pieces root": strings.Repeat("c", 32),
						},
					},
				},
				"meta version": int64(2),
				"name":         "Show.S01.2160p.WEB-DL",
				"piece length": int64(262144),
			},
		})
		if err != nil {
			t.Fatalf("encode pure v2 torrent: %v", err)
		}

		files, err := ExtractTorrentFiles(raw)
		if err != nil {
			t.Fatalf("ExtractTorrentFiles failed: %v", err)
		}
		want := []TorrentMetaFile{
			{Path: "Show.S01.2160p.WEB-DL/README.txt", Size: 64},
			{Path: "Show.S01.2160p.WEB-DL/Season 01/Show.S01E01.2160p.mkv", Size: 1000},
			{Path: "Show.S01.2160p.WEB-DL/Season 01/Show.S01E02.2160p.mkv", Size: 2000},
		}
		if !reflect.DeepEqual(files, want) {
			t.Fatalf("ExtractTorrentFiles pure v2 mismatch:\ngot:  %+v\nwant: %+v", files, want)
		}
	})

	t.Run("pure v2 single file does not duplicate root name", func(t *testing.T) {
		raw := buildV2OnlyTorrentForTest(t, "Movie.2026.2160p.mkv")
		files, err := ExtractTorrentFiles(raw)
		if err != nil {
			t.Fatalf("ExtractTorrentFiles failed: %v", err)
		}
		want := []TorrentMetaFile{
			{Path: "Movie.2026.2160p.mkv", Size: 4194304},
		}
		if !reflect.DeepEqual(files, want) {
			t.Fatalf("ExtractTorrentFiles pure v2 single-file mismatch:\ngot:  %+v\nwant: %+v", files, want)
		}
	})

	t.Run("hybrid single file returns single entry without duplication", func(t *testing.T) {
		raw := buildHybridTorrentForTest(t, "Hybrid.Movie.2026.mkv")
		files, err := ExtractTorrentFiles(raw)
		if err != nil {
			t.Fatalf("ExtractTorrentFiles failed: %v", err)
		}
		want := []TorrentMetaFile{
			{Path: "Hybrid.Movie.2026.mkv", Size: 2097152},
		}
		if !reflect.DeepEqual(files, want) {
			t.Fatalf("ExtractTorrentFiles hybrid single-file mismatch:\ngot:  %+v\nwant: %+v", files, want)
		}
	})

	t.Run("hybrid multi-file prefers v1 files without duplicating file tree", func(t *testing.T) {
		raw, err := BencodeEncode(map[string]any{
			"announce": "https://tracker.example.test/announce",
			"info": map[string]any{
				"file tree": map[string]any{
					"Ep01.mkv": map[string]any{"": map[string]any{"length": int64(1111), "pieces root": strings.Repeat("a", 32)}},
					"Ep02.mkv": map[string]any{"": map[string]any{"length": int64(2222), "pieces root": strings.Repeat("b", 32)}},
				},
				"files": []map[string]any{
					{"length": int64(1111), "path": []string{"Ep01.mkv"}},
					{"length": int64(2222), "path": []string{"Ep02.mkv"}},
				},
				"meta version": int64(2),
				"name":         "Hybrid.Season01",
				"piece length": int64(262144),
				"pieces":       strings.Repeat("x", 20),
			},
		})
		if err != nil {
			t.Fatalf("encode hybrid multi-file torrent: %v", err)
		}
		files, err := ExtractTorrentFiles(raw)
		if err != nil {
			t.Fatalf("ExtractTorrentFiles failed: %v", err)
		}
		want := []TorrentMetaFile{
			{Path: "Hybrid.Season01/Ep01.mkv", Size: 1111},
			{Path: "Hybrid.Season01/Ep02.mkv", Size: 2222},
		}
		if !reflect.DeepEqual(files, want) {
			t.Fatalf("ExtractTorrentFiles hybrid multi-file mismatch:\ngot:  %+v\nwant: %+v", files, want)
		}
	})

	t.Run("pure v1 single file remains compatible", func(t *testing.T) {
		raw := buildV1TorrentForTest(t, "Classic.V1.mkv")
		files, err := ExtractTorrentFiles(raw)
		if err != nil {
			t.Fatalf("ExtractTorrentFiles failed: %v", err)
		}
		want := []TorrentMetaFile{
			{Path: "Classic.V1.mkv", Size: 1048576},
		}
		if !reflect.DeepEqual(files, want) {
			t.Fatalf("ExtractTorrentFiles v1 single-file mismatch:\ngot:  %+v\nwant: %+v", files, want)
		}
	})
}

func TestBatch6C_H10R24_05_BencodeRejectsDuplicateDictKeys(t *testing.T) {
	dupTop := []byte("d4:infod4:name1:ae4:infod4:name1:bee")
	if _, err := BencodeDecode(dupTop); err == nil {
		t.Fatal("BencodeDecode should reject duplicate top-level dict keys")
	}
	if _, err := ComputeTorrentInfoHash(dupTop); err == nil {
		t.Fatal("ComputeTorrentInfoHash should reject duplicate top-level info keys")
	}
	if _, err := ExtractTorrentFiles(dupTop); err == nil {
		t.Fatal("ExtractTorrentFiles should reject duplicate top-level info keys")
	}

	dupNested := []byte("d4:infod4:name1:a4:name1:bee")
	if _, err := BencodeDecode(dupNested); err == nil {
		t.Fatal("BencodeDecode should reject duplicate nested dict keys")
	}
}
