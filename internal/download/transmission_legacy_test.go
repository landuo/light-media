package download

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestNormalizeLegacyRewritesOnlyLegacyKeys(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{
			name:  "nested",
			input: `{"torrent-added":{"hashString":"h","totalSize":9007199254740993},"torrents":[{"hashString":"h","downloadDir":"/下载","files":[{"name":"a.mkv","bytesCompleted":5}],"unknown":{"hashString":"stayCamel","text":"\"hashString\":1"},"labels":["a","b"]}]}`,
			want:  `{"torrent_added":{"hash_string":"h","total_size":9007199254740993},"torrents":[{"hash_string":"h","download_dir":"/下载","files":[{"name":"a.mkv","bytes_completed":5}],"unknown":{"hash_string":"stayCamel","text":"\"hashString\":1"},"labels":["a","b"]}]}`,
		},
		{
			name:  "escaped-key",
			input: `{"hash\u0053tring":"h","name":"a \"hashString\" b"}`,
			want:  `{"hash_string":"h","name":"a \"hashString\" b"}`,
		},
		{
			name:  "whitespace",
			input: "{\n \"hashString\" : \"h\" ,\n \"labels\" : [ \"a\" , \"b\" ]\n}",
			want:  `{"hash_string":"h","labels":["a","b"]}`,
		},
		{
			name:  "scalars",
			input: `{"version":"4.1.3","count":2,"ok":true,"none":null}`,
			want:  `{"version":"4.1.3","count":2,"ok":true,"none":null}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.input), &raw); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(normalizeLegacy(raw))
			if err != nil {
				t.Fatal(err)
			}
			sameJSONValue(t, got, []byte(tc.want))
		})
	}
	for _, input := range []string{`{"hashString":`, `{"hashString"}`, `{"a":1,}`} {
		if got := string(normalizeLegacyValue(json.RawMessage(input))); got != input {
			t.Errorf("malformed %q changed to %q", input, got)
		}
	}
}

func sameJSONValue(t *testing.T, got, want []byte) {
	t.Helper()
	decode := func(b []byte) any {
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatalf("decode %s: %v", b, err)
		}
		return v
	}
	if g, w := decode(got), decode(want); !reflect.DeepEqual(g, w) {
		t.Fatalf("got %s, want %s", got, want)
	}
}
