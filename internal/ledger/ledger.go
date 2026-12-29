package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"prsocial-fleet/internal/core"
	"prsocial-fleet/internal/executor"
)

type DailyPoint struct {
	UTCDate             string `json:"utc_date"`
	FrozenMicroUSD      int64  `json:"frozen_micro_usd"`
	WithdrawableMicroUSD int64 `json:"withdrawable_micro_usd"`
	OnCheckMicroUSD     int64  `json:"on_check_micro_usd"`
	ReturnedMicroUSD    int64  `json:"returned_micro_usd"`
	TasksCount          int    `json:"tasks_count"`
}

type Summary struct {
	TodayUTC                  string       `json:"today_utc"`
	YesterdayUTC              string       `json:"yesterday_utc"`
	TodayMicroUSD             int64        `json:"today_micro_usd"`
	YesterdayMicroUSD         int64        `json:"yesterday_micro_usd"`
	FrozenMicroUSD            int64        `json:"frozen_micro_usd"`
	WithdrawableGrossMicroUSD int64        `json:"withdrawable_gross_micro_usd"`
	ReturnRiskMicroUSD        int64        `json:"return_risk_micro_usd"`
	WithdrawableNetMicroUSD   int64        `json:"withdrawable_net_micro_usd"`
	OnCheckMicroUSD           int64        `json:"on_check_micro_usd"`
	AccruedMicroUSD           int64        `json:"accrued_micro_usd"`
	TotalUnpaidMicroUSD       int64        `json:"total_unpaid_micro_usd"`
	TotalPaidOutMicroUSD      int64        `json:"total_paid_out_micro_usd"`
	TotalReturnedMicroUSD     int64        `json:"total_returned_micro_usd"`
	DailySeries               []DailyPoint `json:"daily_series"`
}

type AccountLiability struct {
	AccountID          int64      `json:"account_id"`
	Username           string     `json:"username"`
	LocalStatus        string     `json:"local_status"`
	PRCheckStatus      string     `json:"pr_check_status"`
	IsPrivate          bool       `json:"is_private"`
	LastSeenAliveAt    *time.Time `json:"last_seen_alive_at"`
	UnpaidMicroUSD     int64      `json:"unpaid_micro_usd"`
	OnCheckMicroUSD    int64      `json:"on_check_micro_usd"`
	AccruedMicroUSD    int64      `json:"accrued_micro_usd"`
	TasksSincePayout   int        `json:"tasks_since_payout"`
	RiskCategory       string     `json:"risk_category"` // ok | checking_risk | return_needed
	RiskReason         string     `json:"risk_reason,omitempty"`
}

type PreWithdrawReport struct {
	CheckedAt               time.Time          `json:"checked_at"`
	CanWithdrawSafely       bool               `json:"can_withdraw_safely"`
	TotalContributors       int                `json:"total_contributors"`
	AliveCount              int                `json:"alive_count"`
	CheckingRiskCount       int                `json:"checking_risk_count"` // >24h inactive -> SOFTWARE_CHECKING
	ReturnNeededCount       int                `json:"return_needed_count"` // dead/banned -> SOFTWARE_RETURN_NEEDED
	TotalReturnRiskMicroUSD int64              `json:"total_return_risk_micro_usd"`
	WithdrawableNetMicroUSD int64              `json:"withdrawable_net_micro_usd"`
	FrozenMicroUSD          int64              `json:"frozen_micro_usd"`
	Recommendation          string             `json:"recommendation"`
	Accounts                []AccountLiability `json:"accounts"`
}

// HealthCheckerFunc executes a lightweight session/profile liveness check for one account.
type HealthCheckerFunc func(ctx context.Context, accountID int64) executor.AccountHealthResult

// Service handles micro-USD UTC accounting, on_check maturity, Pre-Withdraw checks, and payout cycles.
type Service struct {
	store  *core.Store
	logger *core.Logger
	nowFn  func() time.Time
}

func NewService(store *core.Store, logger *core.Logger) *Service {
	return &Service{
		store:  store,
		logger: logger,
		nowFn:  func() time.Time { return time.Now().UTC() },
	}
}

func (s *Service) SetNowFunc(fn func() time.Time) {
	s.nowFn = fn
}

// RecordReportedEarning idempotently records an earning entry when /report or /check accepts an action.
func (s *Service) RecordReportedEarning(ctx context.Context, assignmentID, accountID int64, platform, action string, rewardMicroUSD int64, status string) error {
	if rewardMicroUSD <= 0 {
		return nil
	}
	if status == "" {
		status = "on_check"
	}
	aid := assignmentID
	entry := &core.LedgerEntry{
		AssignmentID:   &aid,
		AccountID:      accountID,
		UTCDate:        s.nowFn().UTC().Format("2006-01-02"),
		Platform:       platform,
		Action:         action,
		AmountMicroUSD: rewardMicroUSD,
		Status:         status,
	}
	_, err := s.store.InsertLedgerEntry(ctx, entry)
	return err
}

// SweepOnCheckMaturity promotes on_check entries -> accrued once verification window passes and account isn't paused/banned.
func (s *Service) SweepOnCheckMaturity(ctx context.Context) (int64, error) {
	st := s.store.GetSettings()
	now := s.nowFn().UTC()
	likeCutoff := now.Add(-time.Duration(st.LikeVerifyMinutes) * time.Minute)
	followCutoff := now.Add(-time.Duration(st.FollowVerifyHours) * time.Hour)

	res, err := s.store.DB().ExecContext(ctx, `
		UPDATE ledger_entries
		SET status = 'accrued', updated_at = CURRENT_TIMESTAMP
		WHERE status = 'on_check'
		  AND payout_cycle_id IS NULL
		  AND account_id IN (
		      SELECT id FROM accounts
		      WHERE local_status NOT IN ('banned', 'logged_out')
		        AND (rest_until IS NULL OR rest_until <= ?)
		  )
		  AND (
		      (action = 'like' AND created_at <= ?)
		      OR (action = 'follow' AND created_at <= ?)
		      OR (action NOT IN ('like', 'follow') AND created_at <= ?)
		  )
	`, now, likeCutoff, followCutoff, likeCutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GetSummary calculates UTC SOFTWARE_HOLD (today + yesterday UTC = 24-48h) vs withdrawable and 14-day series.
func (s *Service) GetSummary(ctx context.Context, days int) (*Summary, error) {
	if days <= 0 || days > 90 {
		days = 14
	}
	now := s.nowFn().UTC()
	todayUTC := now.Format("2006-01-02")
	yesterdayUTC := now.AddDate(0, 0, -1).Format("2006-01-02")

	sum := &Summary{
		TodayUTC:     todayUTC,
		YesterdayUTC: yesterdayUTC,
	}

	// Aggregate unpaid active ledger entries
	rows, err := s.store.DB().QueryContext(ctx, `
		SELECT utc_date, status, COALESCE(SUM(amount_micro_usd), 0), COUNT(*)
		FROM ledger_entries
		GROUP BY utc_date, status
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	dailyMap := make(map[string]*DailyPoint)
	for i := days - 1; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		dailyMap[d] = &DailyPoint{UTCDate: d}
	}

	for rows.Next() {
		var d, status string
		var amt int64
		var cnt int
		if err := rows.Scan(&d, &status, &amt, &cnt); err != nil {
			return nil, err
		}
		isFrozenDay := d == todayUTC || d == yesterdayUTC

		switch status {
		case "paid_out":
			sum.TotalPaidOutMicroUSD += amt
		case "returned":
			sum.TotalReturnedMicroUSD += amt
			if pt, ok := dailyMap[d]; ok {
				pt.ReturnedMicroUSD += amt
			}
		case "on_check", "accrued":
			sum.TotalUnpaidMicroUSD += amt
			if status == "on_check" {
				sum.OnCheckMicroUSD += amt
			} else {
				sum.AccruedMicroUSD += amt
			}
			if d == todayUTC {
				sum.TodayMicroUSD += amt
			} else if d == yesterdayUTC {
				sum.YesterdayMicroUSD += amt
			}
			if isFrozenDay {
				sum.FrozenMicroUSD += amt
			} else {
				sum.WithdrawableGrossMicroUSD += amt
			}
			if pt, ok := dailyMap[d]; ok {
				pt.TasksCount += cnt
				if status == "on_check" {
					pt.OnCheckMicroUSD += amt
				}
				if isFrozenDay {
					pt.FrozenMicroUSD += amt
				} else {
					pt.WithdrawableMicroUSD += amt
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	liabs, err := s.ListAccountLiabilities(ctx)
	if err != nil {
		return nil, err
	}
	for _, al := range liabs {
		if al.RiskCategory == "return_needed" {
			sum.ReturnRiskMicroUSD += al.UnpaidMicroUSD
		}
	}
	sum.WithdrawableNetMicroUSD = sum.WithdrawableGrossMicroUSD - sum.ReturnRiskMicroUSD
	if sum.WithdrawableNetMicroUSD < 0 {
		sum.WithdrawableNetMicroUSD = 0
	}

	sum.DailySeries = make([]DailyPoint, 0, days)
	for i := days - 1; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		sum.DailySeries = append(sum.DailySeries, *dailyMap[d])
	}
	return sum, nil
}

// ListAccountLiabilities computes per-account earnings since the last payout cycle and classifies risk.
func (s *Service) ListAccountLiabilities(ctx context.Context) ([]AccountLiability, error) {
	now := s.nowFn().UTC()
	staleCutoff := now.Add(-24 * time.Hour)

	rows, err := s.store.DB().QueryContext(ctx, `
		SELECT
			a.id, a.username, a.local_status, a.pr_check_status, a.is_private, a.last_seen_alive_at,
			COALESCE(SUM(CASE WHEN l.status IN ('on_check', 'accrued') THEN l.amount_micro_usd ELSE 0 END), 0) AS unpaid,
			COALESCE(SUM(CASE WHEN l.status = 'on_check' THEN l.amount_micro_usd ELSE 0 END), 0) AS on_check_amt,
			COALESCE(SUM(CASE WHEN l.status = 'accrued' THEN l.amount_micro_usd ELSE 0 END), 0) AS accrued_amt,
			COUNT(CASE WHEN l.status IN ('on_check', 'accrued') THEN 1 END) AS tasks_cnt
		FROM accounts a
		INNER JOIN ledger_entries l ON l.account_id = a.id AND l.payout_cycle_id IS NULL
		WHERE l.status IN ('on_check', 'accrued')
		GROUP BY a.id
		HAVING unpaid > 0
		ORDER BY unpaid DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AccountLiability, 0)
	for rows.Next() {
		var al AccountLiability
		var isPriv int
		var lastAlive sql.NullTime
		if err := rows.Scan(
			&al.AccountID, &al.Username, &al.LocalStatus, &al.PRCheckStatus, &isPriv, &lastAlive,
			&al.UnpaidMicroUSD, &al.OnCheckMicroUSD, &al.AccruedMicroUSD, &al.TasksSincePayout,
		); err != nil {
			return nil, err
		}
		al.IsPrivate = isPriv != 0
		if lastAlive.Valid {
			t := lastAlive.Time.UTC()
			al.LastSeenAliveAt = &t
		}
		classifyAccountRisk(&al, staleCutoff)
		out = append(out, al)
	}
	return out, rows.Err()
}

func classifyAccountRisk(al *AccountLiability, staleCutoff time.Time) {
	switch {
	case al.LocalStatus == "banned" || al.LocalStatus == "logged_out" || al.PRCheckStatus == "failed":
		al.RiskCategory = "return_needed"
		al.RiskReason = fmt.Sprintf("Account %s/%s — berisiko SOFTWARE_RETURN_NEEDED ($%.4f)", al.LocalStatus, al.PRCheckStatus, float64(al.UnpaidMicroUSD)/1e6)
	case al.LocalStatus == "checkpoint" || al.LocalStatus == "challenge":
		al.RiskCategory = "return_needed"
		al.RiskReason = "Account terkena checkpoint/challenge — selesaikan verifikasi atau siapkan Return"
	case al.IsPrivate:
		al.RiskCategory = "return_needed"
		al.RiskReason = "Account diset PRIVAT — PR.SOCIAL tidak dapat memverifikasi like/follow"
	case al.LastSeenAliveAt == nil || al.LastSeenAliveAt.Before(staleCutoff):
		al.RiskCategory = "checking_risk"
		al.RiskReason = "Tidak terlihat aktif >24 jam — PR.SOCIAL akan memicu SOFTWARE_CHECKING saat withdraw"
	default:
		al.RiskCategory = "ok"
		al.RiskReason = "Aktif & terverifikasi dalam 24 jam terakhir"
	}
}

// RunPreWithdrawHealthCheck probes all contributing accounts since last payout and generates a Go/No-Go report.
func (s *Service) RunPreWithdrawHealthCheck(ctx context.Context, checker HealthCheckerFunc) (*PreWithdrawReport, error) {
	threads := s.store.GetSettings().HealthcheckThreads
	if threads < 1 {
		threads = 15
	}
	return s.RunPreWithdrawHealthCheckParallel(ctx, threads, checker, nil)
}

// RunPreWithdrawHealthCheckParallel runs concurrent health checks across contributing accounts with live progress callbacks.
func (s *Service) RunPreWithdrawHealthCheckParallel(ctx context.Context, threads int, checker HealthCheckerFunc, onProgress func(done, total int, al AccountLiability)) (*PreWithdrawReport, error) {
	liabs, err := s.ListAccountLiabilities(ctx)
	if err != nil {
		return nil, err
	}

	now := s.nowFn().UTC()
	staleCutoff := now.Add(-24 * time.Hour)
	if threads < 1 {
		threads = 10
	}

	if checker != nil && len(liabs) > 0 {
		sem := make(chan struct{}, threads)
		var wg sync.WaitGroup
		var progMu sync.Mutex
		doneCount := 0
		total := len(liabs)

		for i := range liabs {
			i := i
			accID := liabs[i].AccountID
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				res := checker(ctx, accID)
				acc, err := s.store.GetAccount(ctx, accID)
				if err == nil {
					t := now
					acc.LastHealthCheckAt = &t
					acc.IsPrivate = res.IsPrivate
					if res.PlatformID != "" {
						acc.PlatformUID = res.PlatformID
					}
					if res.Alive {
						acc.LastSeenAliveAt = &t
						if acc.LocalStatus == "banned" || acc.LocalStatus == "logged_out" {
							acc.LocalStatus = "idle"
						}
					} else {
						switch res.Status {
						case "banned", "logged_out", "checkpoint", "challenge":
							acc.LocalStatus = res.Status
						}
						acc.LastError = res.Error
					}
					_ = s.store.UpdateAccount(ctx, acc)
					liabs[i].LocalStatus = acc.LocalStatus
					liabs[i].IsPrivate = acc.IsPrivate
					liabs[i].LastSeenAliveAt = acc.LastSeenAliveAt
					classifyAccountRisk(&liabs[i], staleCutoff)
				}
				progMu.Lock()
				doneCount++
				d := doneCount
				snap := liabs[i]
				progMu.Unlock()
				if onProgress != nil {
					onProgress(d, total, snap)
				}
			}()
		}
		wg.Wait()
	}

	sum, err := s.GetSummary(ctx, 14)
	if err != nil {
		return nil, err
	}

	rep := &PreWithdrawReport{
		CheckedAt:               now,
		TotalContributors:       len(liabs),
		WithdrawableNetMicroUSD: sum.WithdrawableNetMicroUSD,
		FrozenMicroUSD:          sum.FrozenMicroUSD,
		Accounts:                liabs,
	}
	for _, al := range liabs {
		switch al.RiskCategory {
		case "ok":
			rep.AliveCount++
		case "checking_risk":
			rep.CheckingRiskCount++
		case "return_needed":
			rep.ReturnNeededCount++
			rep.TotalReturnRiskMicroUSD += al.UnpaidMicroUSD
		}
	}

	rep.CanWithdrawSafely = rep.ReturnNeededCount == 0 && rep.WithdrawableNetMicroUSD > 0
	switch {
	case rep.ReturnNeededCount > 0:
		rep.Recommendation = fmt.Sprintf("TAHAN WITHDRAW: %d akun mati/bermasalah (eksposur SOFTWARE_RETURN_NEEDED $%.4f). Lakukan Return di PR.SOCIAL Dashboard lalu tandai Return Akun.", rep.ReturnNeededCount, float64(rep.TotalReturnRiskMicroUSD)/1e6)
	case rep.CheckingRiskCount > 0:
		rep.Recommendation = fmt.Sprintf("WASPADA SOFTWARE_CHECKING: %d akun belum dicek >24 jam. PR.SOCIAL mungkin meminta tunggu beberapa menit saat withdraw.", rep.CheckingRiskCount)
	case rep.WithdrawableNetMicroUSD <= 0:
		rep.Recommendation = "Belum ada saldo withdrawable (seluruh saldo masih dalam 24-48h UTC SOFTWARE_HOLD)."
	default:
		rep.Recommendation = fmt.Sprintf("AMAN WITHDRAW: Semua %d akun penyumbang hidup & publik. Estimasi cair: $%.4f.", rep.AliveCount, float64(rep.WithdrawableNetMicroUSD)/1e6)
	}

	if s.logger != nil {
		s.logger.Info(ctx, "ledger", "pre_withdraw_check", rep.Recommendation, map[string]any{
			"contributors": rep.TotalContributors,
			"return_risk":  rep.TotalReturnRiskMicroUSD,
		})
	}
	return rep, nil
}

// RecordAccountReturn records Dashboard -> Return deduction for a dead/banned account and resets its unpaid liability.
func (s *Service) RecordAccountReturn(ctx context.Context, accountID int64, note string) (*core.PayoutCycle, error) {
	acc, err := s.store.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}

	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var sumAmt int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(amount_micro_usd), 0)
		FROM ledger_entries
		WHERE account_id = ? AND payout_cycle_id IS NULL AND status IN ('on_check', 'accrued')
	`, accountID).Scan(&sumAmt); err != nil {
		return nil, err
	}

	riskJSON, _ := json.Marshal([]map[string]any{{"account_id": accountID, "username": acc.Username, "sum_micro_usd": sumAmt}})
	now := s.nowFn().UTC()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO payout_cycles(kind, requested_micro_usd, settled_micro_usd, status, risk_accounts_json, note, created_at, completed_at)
		VALUES('return_deduction', ?, ?, 'recorded', ?, ?, ?, ?)
	`, sumAmt, sumAmt, string(riskJSON), core.Sanitize(note), now, now)
	if err != nil {
		return nil, err
	}
	cycleID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE ledger_entries
		SET status = 'returned', payout_cycle_id = ?, updated_at = CURRENT_TIMESTAMP
		WHERE account_id = ? AND payout_cycle_id IS NULL AND status IN ('on_check', 'accrued')
	`, cycleID, accountID); err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE accounts SET pr_link_status = 'unlinked', enabled = 0, local_status = 'banned', updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, accountID); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	pc := &core.PayoutCycle{
		ID:                cycleID,
		Kind:              "return_deduction",
		RequestedMicroUSD: sumAmt,
		SettledMicroUSD:   sumAmt,
		Status:            "recorded",
		RiskAccountsJSON:  string(riskJSON),
		Note:              core.Sanitize(note),
		CreatedAt:         now,
		CompletedAt:       &now,
	}
	if s.logger != nil {
		s.logger.Warn(ctx, "ledger", "account_returned", fmt.Sprintf("Recorded SOFTWARE_RETURN_NEEDED for @%s ($%.4f)", acc.Username, float64(sumAmt)/1e6), map[string]any{"cycle_id": cycleID})
	}
	return pc, nil
}

// RecordWithdrawCompleted closes the current payout cycle for all eligible (<= UTC-2) earnings so SOFTWARE_RETURN_NEEDED resets cleanly.
func (s *Service) RecordWithdrawCompleted(ctx context.Context, requestedMicroUSD int64, note string) (*core.PayoutCycle, error) {
	now := s.nowFn().UTC()
	yesterdayUTC := now.AddDate(0, 0, -1).Format("2006-01-02")

	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var eligibleAmt int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(amount_micro_usd), 0)
		FROM ledger_entries
		WHERE payout_cycle_id IS NULL
		  AND status IN ('on_check', 'accrued')
		  AND utc_date < ?
	`, yesterdayUTC).Scan(&eligibleAmt); err != nil {
		return nil, err
	}

	settledAmt := requestedMicroUSD
	if settledAmt <= 0 {
		settledAmt = eligibleAmt
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO payout_cycles(kind, requested_micro_usd, settled_micro_usd, status, risk_accounts_json, note, created_at, completed_at)
		VALUES('withdraw', ?, ?, 'recorded', '[]', ?, ?, ?)
	`, requestedMicroUSD, settledAmt, core.Sanitize(note), now, now)
	if err != nil {
		return nil, err
	}
	cycleID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}

	// Mark withdrawable entries (<= UTC-2) as paid_out and attached to this payout cycle.
	if _, err := tx.ExecContext(ctx, `
		UPDATE ledger_entries
		SET status = 'paid_out', payout_cycle_id = ?, updated_at = CURRENT_TIMESTAMP
		WHERE payout_cycle_id IS NULL
		  AND status IN ('on_check', 'accrued')
		  AND utc_date < ?
	`, cycleID, yesterdayUTC); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	pc := &core.PayoutCycle{
		ID:                cycleID,
		Kind:              "withdraw",
		RequestedMicroUSD: requestedMicroUSD,
		SettledMicroUSD:   settledAmt,
		Status:            "recorded",
		RiskAccountsJSON:  "[]",
		Note:              core.Sanitize(note),
		CreatedAt:         now,
		CompletedAt:       &now,
	}
	if s.logger != nil {
		s.logger.Info(ctx, "ledger", "withdraw_recorded", fmt.Sprintf("Closed payout cycle #%d ($%.4f settled)", cycleID, float64(settledAmt)/1e6), map[string]any{"cycle_id": cycleID})
	}
	return pc, nil
}
