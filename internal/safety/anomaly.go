package safety

import (
	"fmt"
	"os"
	"strconv"
)

// AnomalyAction は急変ガードの判定結果として取るべき行動を表す。
type AnomalyAction int

const (
	AnomalyPass  AnomalyAction = iota // 正常範囲。そのまま適用してよい
	AnomalyWarn                       // 警告のみ。適用は続行する
	AnomalyBlock                      // 中止。適用してはならない
)

// 絶対件数判定の閾値（ハンドオーバー文書 §5.7 で固定値として確定）。
// 前回件数が MinCount 未満のときに、割合判定の代わりに用いる。
const (
	absoluteDecreaseThreshold = 20
	absoluteIncreaseThreshold = 50
)

// デフォルトの急変ガード設定値（ハンドオーバー文書 §5.7）。
const (
	defaultDecreasePct = 20
	defaultIncreasePct = 50
	defaultMinCount    = 100
)

// AnomalyConfig は急変ガードの閾値設定である。
type AnomalyConfig struct {
	DecreasePct int // 減少判定の閾値（%）。既定 20
	IncreasePct int // 増加判定の閾値（%）。既定 50
	MinCount    int // この件数未満では割合ではなく絶対件数で判定する。既定 100
}

// AnomalyResult は急変ガードの判定結果である。
type AnomalyResult struct {
	Action  AnomalyAction
	Message string // 検知内容の説明（日本語、秘匿情報は含まない）
}

// NewAnomalyConfig は既定値に ANOMALY_DECREASE_PCT / ANOMALY_INCREASE_PCT /
// ANOMALY_MIN_COUNT の env オーバーライドを適用して返す。
// 未設定・不正な値（0以下・非数値）の場合はその項目の既定値を使う。
func NewAnomalyConfig() *AnomalyConfig {
	cfg := &AnomalyConfig{
		DecreasePct: defaultDecreasePct,
		IncreasePct: defaultIncreasePct,
		MinCount:    defaultMinCount,
	}

	if n, ok := envPositiveInt("ANOMALY_DECREASE_PCT"); ok {
		cfg.DecreasePct = n
	}
	if n, ok := envPositiveInt("ANOMALY_INCREASE_PCT"); ok {
		cfg.IncreasePct = n
	}
	if n, ok := envPositiveInt("ANOMALY_MIN_COUNT"); ok {
		cfg.MinCount = n
	}

	return cfg
}

func envPositiveInt(key string) (int, bool) {
	v := os.Getenv(key)
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// Check は件数急変を判定する（per-target 比較。集計値では誤検知するため、
// 呼び出し側は必ずターゲット単位で本関数を呼ぶこと）。
//
//   - prevCount: 前回適用件数（state.TargetState.LastAppliedCount）
//   - newCount: 今回適用予定件数
//   - isRecovery: consecutive_failures > 0 → 0 への遷移（長期ダウンからの復帰）か
//
// prevCount が 0（初回で判定不可）の場合は常に Pass を返す。
// 復帰時は減少判定に引っかかっても Block ではなく Warn とする
// （長期ダウン後は前回件数が古く誤発火しやすいため、中断はしない）。
func (ac *AnomalyConfig) Check(prevCount, newCount int, isRecovery bool) AnomalyResult {
	if prevCount == 0 {
		return AnomalyResult{Action: AnomalyPass}
	}

	if prevCount < ac.MinCount {
		decrease := prevCount - newCount
		increase := newCount - prevCount

		if decrease >= absoluteDecreaseThreshold {
			return anomalyDecreaseResult(prevCount, newCount, decrease, isRecovery,
				fmt.Sprintf("前回件数が%d件未満のため絶対件数判定: 減少%d件（閾値%d件）", ac.MinCount, decrease, absoluteDecreaseThreshold))
		}
		if increase >= absoluteIncreaseThreshold {
			return AnomalyResult{
				Action: AnomalyWarn,
				Message: fmt.Sprintf("前回件数が%d件未満のため絶対件数判定: 増加%d件（閾値%d件）。prev=%d new=%d",
					ac.MinCount, increase, absoluteIncreaseThreshold, prevCount, newCount),
			}
		}
		return AnomalyResult{Action: AnomalyPass}
	}

	decreasePct := (prevCount - newCount) * 100 / prevCount
	increasePct := (newCount - prevCount) * 100 / prevCount

	if decreasePct >= ac.DecreasePct {
		return anomalyDecreaseResult(prevCount, newCount, prevCount-newCount, isRecovery,
			fmt.Sprintf("割合判定: 減少%d%%（閾値%d%%）", decreasePct, ac.DecreasePct))
	}
	if increasePct >= ac.IncreasePct {
		return AnomalyResult{
			Action: AnomalyWarn,
			Message: fmt.Sprintf("割合判定: 増加%d%%（閾値%d%%）。prev=%d new=%d",
				increasePct, ac.IncreasePct, prevCount, newCount),
		}
	}
	return AnomalyResult{Action: AnomalyPass}
}

// anomalyDecreaseResult は減少検知時の Action を決定する。
// 復帰時（isRecovery=true）は Block ではなく Warn とし、中断しない。
func anomalyDecreaseResult(prevCount, newCount, decrease int, isRecovery bool, detail string) AnomalyResult {
	action := AnomalyBlock
	suffix := ""
	if isRecovery {
		action = AnomalyWarn
		suffix = "（復帰時のため中断せず警告のみ）"
	}
	return AnomalyResult{
		Action:  action,
		Message: fmt.Sprintf("%s。prev=%d new=%d%s", detail, prevCount, newCount, suffix),
	}
}
