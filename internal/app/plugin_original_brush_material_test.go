package app

import (
	"errors"
	"fmt"
	"testing"
)

func TestBrushMaterialTransient(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"transport", errors.New("site_transport_error"), true},
		{"wrapped transport", fmt.Errorf("material: %w", errors.New("site_transport_error")), true},
		{"read", errors.New("site_read_error"), true},
		{"changed site", bad("SITE_CHANGED", "刷流站点在选种后已变化"), false},
		{"http status", errors.New("site_http_error"), false},
		{"invalid value", bad("INVALID_PLUGIN_VALUE", "刷流RSS材料地址无效"), false},
	} {
		if got := brushMaterialTransient(tc.err); got != tc.want {
			t.Fatalf("%s: brushMaterialTransient(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
