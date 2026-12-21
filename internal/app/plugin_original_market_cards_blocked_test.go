package app

import (
	"testing"

	"light-media/internal/plugins"
	"light-media/internal/plugins/artifacts"
)

func TestOriginalMarketCardsRetainBlockedGoUpdateButNotPythonMetadata(t *testing.T) {
	incompatible := false
	local := pluginCard{InstanceID: "OwnedStandardFixture", Manifest: plugins.Manifest{Version: "1.0"}, Installed: true}
	blocked := artifacts.Discovery{
		PluginID:                "OwnedStandardFixture",
		CurrentVersion:          "2.0",
		RepositoryURL:           "https://owned.invalid/repo",
		SystemVersionCompatible: &incompatible,
		SystemVersionMessage:    "插件要求 MoviePilot 版本 >=3，当前版本 v2.15.7 不满足，已拒绝安装",
		UnavailableReason:       "插件要求 MoviePilot 版本 >=3，当前版本 v2.15.7 不满足，已拒绝安装",
	}
	cards := a_generateCards([]pluginCard{local}, []artifacts.Discovery{blocked})
	if len(cards) != 1 || !cards[0].HasUpdate || cards[0].Available || cards[0].UpdateBlockedReason == "" || cards[0].SystemVersionCompatible == nil || *cards[0].SystemVersionCompatible {
		t.Fatalf("blocked Go update card = %+v, want retained update with reason", cards)
	}

	python := artifacts.Discovery{
		PluginID:          "AutoSignIn",
		CurrentVersion:    "3.0.14",
		RepositoryURL:     "https://github.com/jxxghp/MoviePilot-Plugins",
		UnavailableReason: "原 MoviePilot Python 插件元数据，仅供查看；需重写并发布 Go 制品后才能安装",
	}
	installed := pluginCard{InstanceID: "AutoSignIn", Manifest: plugins.Manifest{Version: "2.9.15"}, Installed: true}
	if cards = a_generateCards([]pluginCard{installed}, []artifacts.Discovery{python}); len(cards) != 0 {
		t.Fatalf("upstream-only Python metadata must not offer an update: %+v", cards)
	}
}
