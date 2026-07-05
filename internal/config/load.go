package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// defaultConfigPath はカレントディレクトリの config.yaml。
const defaultConfigPath = "./config.yaml"

// dockerConfigPath は Docker 運用を想定した固定パス。
const dockerConfigPath = "/etc/emma/config.yaml"

// Load は config を探索順に従ってロードし、バリデーションを行う。
//
// 探索順:
//  1. flagPath（--config フラグの値。空でなければ最優先）
//  2. CONFIG_PATH env（空でなければ）
//  3. ./config.yaml
//  4. /etc/emma/config.yaml
//
// いずれの候補も存在しない場合はエラーを返す。
func Load(flagPath string) (*Config, error) {
	// --config で明示的に指定されたパスが存在しない場合は、他の候補へ
	// フォールバックせず即座にエラーとする。タイプミスしたパスを無視して
	// 別の設定ファイル（本番用など）を誤って読み込むことを防ぐ。
	if flagPath != "" {
		if info, err := os.Stat(flagPath); err != nil || info.IsDir() {
			return nil, fmt.Errorf("config: --config で指定された設定ファイル %q が見つかりません", flagPath)
		}
	}

	path := firstExisting([]string{
		flagPath,
		os.Getenv("CONFIG_PATH"),
		defaultConfigPath,
		dockerConfigPath,
	})
	if path == "" {
		return nil, fmt.Errorf("config: 設定ファイルが見つかりません（--config, CONFIG_PATH, %s, %s のいずれも存在しません）", defaultConfigPath, dockerConfigPath)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: 設定ファイル %q の読み込みに失敗しました: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config: 設定ファイル %q の YAML パースに失敗しました: %w", path, err)
	}

	if err := Validate(&cfg); err != nil {
		return nil, fmt.Errorf("config: 設定ファイル %q のバリデーションに失敗しました:\n%w", path, err)
	}

	return &cfg, nil
}

// firstExisting は候補パスのうち、空文字でなく実在するファイルを指す最初のものを返す。
// 該当が無ければ空文字を返す。
func firstExisting(paths []string) string {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}
