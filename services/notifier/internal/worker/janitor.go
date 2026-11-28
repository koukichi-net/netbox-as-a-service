package worker

import (
	"context"
	"log/slog"
	"time"
)

type Cleaner interface {
	PurgeFailedData(ctx context.Context, retention time.Duration) (int64, error)
	DeleteOld(ctx context.Context, retention time.Duration) (int64, error)
}

// Janitor は定期的に、failed の行の data（FAILED_DATA_RETENTION を過ぎたもの）と、
// 古い sent / failed の行（MESSAGE_RETENTION を過ぎたもの）を消す。
type Janitor struct {
	Store               Cleaner
	FailedDataRetention time.Duration
	MessageRetention    time.Duration
	Interval            time.Duration // 既定 10 分
	Log                 *slog.Logger
}

// RunOnce は 1 回分の掃除をする。
func (j *Janitor) RunOnce(ctx context.Context) error {
	purged, err := j.Store.PurgeFailedData(ctx, j.FailedDataRetention)
	if purged > 0 {
		j.Log.Info("failed の行の data を消しました", "count", purged)
	}
	if err != nil {
		return err
	}
	deleted, err := j.Store.DeleteOld(ctx, j.MessageRetention)
	if deleted > 0 {
		j.Log.Info("保存期間を過ぎた行を消しました", "count", deleted)
	}
	return err
}

// Run は起動時と Interval ごとに RunOnce を呼ぶ。ctx が終わると戻る。
func (j *Janitor) Run(ctx context.Context) {
	interval := j.Interval
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := j.RunOnce(ctx); err != nil && ctx.Err() == nil {
			j.Log.Error("掃除に失敗しました", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
