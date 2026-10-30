package main

import (
	"fmt"
	"time"

	"go.uber.org/zap"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/service/adfilter"
)

// buildLLMBatcher builds the process-wide LLM ad-filter judge and batcher
// from the global llm_ad_filter config. It returns (nil, nil) when the
// feature is not configured — the per-bot Superuser toggle is then a no-op
// and no LLM calls happen.
//
// When the judge is enabled and llm_ad_filter.profile_bait.mode is "observe"
// or "block", exactly one shared ProfileInspector is attached to the batcher
// via WithProfileInspector. The mode value comes from validated config
// (the loader rejects non-"off" modes without global credentials and only
// accepts off/observe/block). Off never constructs or queries a profile
// inspector. Construction makes no endpoint requests.
func buildLLMBatcher(cfg *config.Config, log *zap.Logger) (*adfilter.Batcher, error) {
	judge, err := adfilter.NewJudge(&cfg.LLMAdFilter, &cfg.Proxy, log)
	if err != nil {
		return nil, err
	}
	if judge == nil {
		return nil, nil
	}

	window := time.Duration(cfg.LLMAdFilter.BatchWindowSeconds) * time.Second
	options := []adfilter.BatcherOption{}
	if mode := cfg.LLMAdFilter.ProfileBait.Mode; mode != "off" {
		profileJudge, ok := judge.(adfilter.ProfileJudge)
		if !ok {
			return nil, fmt.Errorf("llm_ad_filter provider %q does not support profile inspection", cfg.LLMAdFilter.Provider)
		}
		options = append(options, adfilter.WithProfileInspector(
			adfilter.NewProfileInspector(cfg.LLMAdFilter, profileJudge, log)))
		log.Info("LLM ad-filter profile-bait inspection enabled",
			zap.String("profile_mode", mode))
	}

	batcher := adfilter.NewBatcher(judge, window, log, options...)
	log.Info("LLM ad-filter judge enabled",
		zap.String("provider", cfg.LLMAdFilter.Provider),
		zap.String("model", cfg.LLMAdFilter.Model),
		zap.Duration("batch_window", window))
	return batcher, nil
}
