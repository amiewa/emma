package safety

import (
	"testing"

	"github.com/amiewa/emma/internal/state"
)

func TestIsFirstRun_UninitializedStateIsFirstRun(t *testing.T) {
	st := &state.TargetState{}
	if !IsFirstRun(st) {
		t.Fatalf("Initialized=false のとき IsFirstRun は true を返すべき")
	}
}

func TestIsFirstRun_InitializedStateIsNotFirstRun(t *testing.T) {
	st := &state.TargetState{Initialized: true}
	if IsFirstRun(st) {
		t.Fatalf("Initialized=true のとき IsFirstRun は false を返すべき")
	}
}

func defaultConfig() *AnomalyConfig {
	return &AnomalyConfig{DecreasePct: defaultDecreasePct, IncreasePct: defaultIncreasePct, MinCount: defaultMinCount}
}

func TestAnomalyCheck_FirstRunAlwaysPass(t *testing.T) {
	result := defaultConfig().Check(0, 12345, false)
	if result.Action != AnomalyPass {
		t.Fatalf("prevCount=0 のとき Action=%v, want Pass", result.Action)
	}
}

func TestAnomalyCheck_DecreaseOver20PercentBlocks(t *testing.T) {
	// 1000 → 700: 30%減少
	result := defaultConfig().Check(1000, 700, false)
	if result.Action != AnomalyBlock {
		t.Fatalf("30%%減少で Action=%v, want Block", result.Action)
	}
}

func TestAnomalyCheck_DecreaseExactly20PercentBlocks(t *testing.T) {
	// 1000 → 800: ちょうど20%減少（境界値、閾値含む）
	result := defaultConfig().Check(1000, 800, false)
	if result.Action != AnomalyBlock {
		t.Fatalf("ちょうど20%%減少で Action=%v, want Block", result.Action)
	}
}

func TestAnomalyCheck_IncreaseOver50PercentWarnsButContinues(t *testing.T) {
	// 1000 → 1600: 60%増加
	result := defaultConfig().Check(1000, 1600, false)
	if result.Action != AnomalyWarn {
		t.Fatalf("60%%増加で Action=%v, want Warn", result.Action)
	}
}

func TestAnomalyCheck_IncreaseExactly50PercentWarns(t *testing.T) {
	// 1000 → 1500: ちょうど50%増加（境界値、閾値含む）
	result := defaultConfig().Check(1000, 1500, false)
	if result.Action != AnomalyWarn {
		t.Fatalf("ちょうど50%%増加で Action=%v, want Warn", result.Action)
	}
}

func TestAnomalyCheck_SmallAbsoluteCountBelowThresholdPasses(t *testing.T) {
	// 前回50件→今回35件: 15件減（30%減だが100件未満のため絶対値判定。15件 < 20件 → Pass）
	result := defaultConfig().Check(50, 35, false)
	if result.Action != AnomalyPass {
		t.Fatalf("50->35(15件減、閾値20件未満) で Action=%v, want Pass", result.Action)
	}
}

func TestAnomalyCheck_SmallAbsoluteCountAtThresholdBlocks(t *testing.T) {
	// 前回50件→今回25件: 25件減（100件未満のため絶対値判定。25件 >= 20件 → Block）
	result := defaultConfig().Check(50, 25, false)
	if result.Action != AnomalyBlock {
		t.Fatalf("50->25(25件減、閾値20件以上) で Action=%v, want Block", result.Action)
	}
}

func TestAnomalyCheck_SmallAbsoluteIncreaseBelowThresholdPasses(t *testing.T) {
	// 前回50件→今回90件: 40件増（100件未満のため絶対値判定。40件 < 50件 → Pass）
	result := defaultConfig().Check(50, 90, false)
	if result.Action != AnomalyPass {
		t.Fatalf("50->90(40件増、閾値50件未満) で Action=%v, want Pass", result.Action)
	}
}

func TestAnomalyCheck_SmallAbsoluteIncreaseAtThresholdWarns(t *testing.T) {
	// 前回50件→今回100件: 50件増（100件未満のため絶対値判定。50件 >= 50件 → Warn）
	result := defaultConfig().Check(50, 100, false)
	if result.Action != AnomalyWarn {
		t.Fatalf("50->100(50件増、閾値50件以上) で Action=%v, want Warn", result.Action)
	}
}

func TestAnomalyCheck_RecoveryExceptionDowngradesBlockToWarn(t *testing.T) {
	// 30%減少（本来Block相当）だが復帰時のため中断しない
	result := defaultConfig().Check(1000, 700, true)
	if result.Action != AnomalyWarn {
		t.Fatalf("復帰時の30%%減少で Action=%v, want Warn（中断しない）", result.Action)
	}
}

func TestAnomalyCheck_RecoveryExceptionDoesNotAffectIncreaseWarn(t *testing.T) {
	// 増加は元々Warnなので復帰フラグの有無で結果は変わらない
	result := defaultConfig().Check(1000, 1600, true)
	if result.Action != AnomalyWarn {
		t.Fatalf("復帰時の60%%増加で Action=%v, want Warn", result.Action)
	}
}

func TestAnomalyCheck_NoChangePasses(t *testing.T) {
	result := defaultConfig().Check(1000, 1000, false)
	if result.Action != AnomalyPass {
		t.Fatalf("変化なしで Action=%v, want Pass", result.Action)
	}
}

func TestAnomalyCheck_BlockMessageIsNotEmpty(t *testing.T) {
	// safety パッケージはそもそもトークン・URL等の秘匿情報を扱わない設計
	// のため、ここでは通知に使うMessageが確実に埋まっていることのみ確認する。
	result := defaultConfig().Check(1000, 700, false)
	if result.Message == "" {
		t.Fatalf("Block時にMessageが空")
	}
}

func TestAnomalyCheck_MinCountBoundaryUsesPercentageJudgement(t *testing.T) {
	// prevCount == MinCount(100) は「MinCount未満」に該当しないため割合判定の
	// コードパスに入る（`prevCount < ac.MinCount` が false になる境界）。
	// なお prevCount=100 のとき絶対件数閾値(50件)と割合閾値(50%)は数値として
	// 一致するため、この境界単体では両分岐の判定結果を区別できない。
	// ここでは境界値でも意図通りWarnを返すことのみを確認する。
	result := defaultConfig().Check(100, 150, false)
	if result.Action != AnomalyWarn {
		t.Fatalf("prevCount=MinCount(100)で50%%増加はWarnになるべき: Action=%v", result.Action)
	}
}

func TestAnomalyCheck_AbsoluteDecreaseWithRecoveryWarns(t *testing.T) {
	// 絶対件数判定分岐×復帰時の組み合わせ: 50->25(25件減、Block相当)だが復帰時はWarn
	result := defaultConfig().Check(50, 25, true)
	if result.Action != AnomalyWarn {
		t.Fatalf("絶対件数判定×復帰時で Action=%v, want Warn", result.Action)
	}
}

func TestAnomalyCheck_WithConfigFromEnvOverride(t *testing.T) {
	t.Setenv("ANOMALY_DECREASE_PCT", "10")
	t.Setenv("ANOMALY_INCREASE_PCT", "")
	t.Setenv("ANOMALY_MIN_COUNT", "")

	cfg := NewAnomalyConfig()
	// DecreasePctのみ上書き、IncreasePct/MinCountは既定値のまま。
	if cfg.DecreasePct != 10 {
		t.Fatalf("DecreasePct = %d, want 10", cfg.DecreasePct)
	}
	if cfg.IncreasePct != defaultIncreasePct || cfg.MinCount != defaultMinCount {
		t.Fatalf("未設定の項目は既定値のままであるべき: %+v", cfg)
	}

	// 15%減少: 上書き後の閾値(10%)ではBlock、既定閾値(20%)ではPassになるはずの値で
	// env上書きが実際に Check の判定へ反映されることを確認する。
	result := cfg.Check(1000, 850, false)
	if result.Action != AnomalyBlock {
		t.Fatalf("DecreasePct=10でCheck(1000,850)はBlockになるべき: Action=%v", result.Action)
	}
}

func TestNewAnomalyConfig_DefaultsWhenEnvUnset(t *testing.T) {
	cfg := NewAnomalyConfig()
	if cfg.DecreasePct != defaultDecreasePct || cfg.IncreasePct != defaultIncreasePct || cfg.MinCount != defaultMinCount {
		t.Fatalf("env未設定時のデフォルトが不正: %+v", cfg)
	}
}

func TestNewAnomalyConfig_EnvOverride(t *testing.T) {
	t.Setenv("ANOMALY_DECREASE_PCT", "10")
	t.Setenv("ANOMALY_INCREASE_PCT", "30")
	t.Setenv("ANOMALY_MIN_COUNT", "200")

	cfg := NewAnomalyConfig()
	if cfg.DecreasePct != 10 {
		t.Errorf("DecreasePct = %d, want 10", cfg.DecreasePct)
	}
	if cfg.IncreasePct != 30 {
		t.Errorf("IncreasePct = %d, want 30", cfg.IncreasePct)
	}
	if cfg.MinCount != 200 {
		t.Errorf("MinCount = %d, want 200", cfg.MinCount)
	}
}

func TestNewAnomalyConfig_InvalidEnvFallsBackToDefault(t *testing.T) {
	t.Setenv("ANOMALY_DECREASE_PCT", "not-a-number")
	t.Setenv("ANOMALY_INCREASE_PCT", "0")
	t.Setenv("ANOMALY_MIN_COUNT", "-5")

	cfg := NewAnomalyConfig()
	if cfg.DecreasePct != defaultDecreasePct {
		t.Errorf("不正値(非数値) DecreasePct = %d, want default %d", cfg.DecreasePct, defaultDecreasePct)
	}
	if cfg.IncreasePct != defaultIncreasePct {
		t.Errorf("不正値(0) IncreasePct = %d, want default %d", cfg.IncreasePct, defaultIncreasePct)
	}
	if cfg.MinCount != defaultMinCount {
		t.Errorf("不正値(負数) MinCount = %d, want default %d", cfg.MinCount, defaultMinCount)
	}
}
