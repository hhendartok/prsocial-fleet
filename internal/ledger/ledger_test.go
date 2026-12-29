package ledger_test

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"testing"
	"time"

	"prsocial-fleet/internal/core"
	"prsocial-fleet/internal/executor"
	"prsocial-fleet/internal/ledger"
)

func TestUTCFreezeHoldAndReturnNeeded(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := core.NewVault(key, 1)
	st, err := core.OpenStore(filepath.Join(t.TempDir(), "ledger.db"), v, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	encC, _ := v.EncryptBytes([]byte(`{"sessionid":"s","csrftoken":"c"}`))

	accAlive := &core.Account{Platform: "instagram", Username: "alive_acc", CookiesEnc: encC, Enabled: true, LocalStatus: "idle"}
	accDead := &core.Account{Platform: "instagram", Username: "dead_acc", CookiesEnc: encC, Enabled: true, LocalStatus: "banned"}
	idAlive, err := st.CreateAccount(ctx, accAlive)
	if err != nil {
		t.Fatal(err)
	}
	idDead, err := st.CreateAccount(ctx, accDead)
	if err != nil {
		t.Fatal(err)
	}

	// Pin UTC clock to 2026-12-18 12:00:00 UTC
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc := ledger.NewService(st, nil)
	svc.SetNowFunc(func() time.Time { return fixedNow })

	// Mark alive_acc seen 1h ago
	seen := fixedNow.Add(-1 * time.Hour)
	a1, _ := st.GetAccount(ctx, idAlive)
	a1.LastSeenAliveAt = &seen
	_ = st.UpdateAccount(ctx, a1)

	// Insert earnings across 3 UTC days:
	// 2026-12-16 (UTC-2 -> WITHDRAWABLE): alive $0.50, dead $0.20
	// 2026-12-17 (UTC-1 -> FROZEN 24-48h): alive $0.30
	// 2026-12-18 (UTC-0 -> FROZEN 24-48h): alive $0.10
	entries := []core.LedgerEntry{
		{AccountID: idAlive, UTCDate: "2026-12-16", Platform: "instagram", Action: "like", AmountMicroUSD: 500_000, Status: "accrued"},
		{AccountID: idDead, UTCDate: "2026-12-16", Platform: "instagram", Action: "follow", AmountMicroUSD: 200_000, Status: "accrued"},
		{AccountID: idAlive, UTCDate: "2026-12-17", Platform: "instagram", Action: "like", AmountMicroUSD: 300_000, Status: "accrued"},
		{AccountID: idAlive, UTCDate: "2026-12-18", Platform: "instagram", Action: "like", AmountMicroUSD: 100_000, Status: "on_check"},
	}
	for i := range entries {
		if _, err := st.InsertLedgerEntry(ctx, &entries[i]); err != nil {
			t.Fatal(err)
		}
	}

	sum, err := svc.GetSummary(ctx, 14)
	if err != nil {
		t.Fatal(err)
	}
	if sum.FrozenMicroUSD != 400_000 {
		t.Fatalf("expected frozen 400000 (today+yesterday UTC), got %d", sum.FrozenMicroUSD)
	}
	if sum.WithdrawableGrossMicroUSD != 700_000 {
		t.Fatalf("expected withdrawable gross 700000, got %d", sum.WithdrawableGrossMicroUSD)
	}
	if sum.ReturnRiskMicroUSD != 200_000 {
		t.Fatalf("expected return risk 200000 from dead_acc, got %d", sum.ReturnRiskMicroUSD)
	}
	if sum.WithdrawableNetMicroUSD != 500_000 {
		t.Fatalf("expected withdrawable net 500000, got %d", sum.WithdrawableNetMicroUSD)
	}

	// Pre-withdraw health check must flag dead_acc and block safe withdraw
	rep, err := svc.RunPreWithdrawHealthCheck(ctx, func(ctx context.Context, accountID int64) executor.AccountHealthResult {
		if accountID == idDead {
			return executor.AccountHealthResult{Alive: false, Status: "banned", Error: "banned"}
		}
		return executor.AccountHealthResult{Alive: true, Status: "alive"}
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.CanWithdrawSafely || rep.ReturnNeededCount != 1 || rep.TotalReturnRiskMicroUSD != 200_000 {
		t.Fatalf("unexpected pre-withdraw report: %+v", rep)
	}

	// Record Return for dead_acc -> clears return risk
	pcRet, err := svc.RecordAccountReturn(ctx, idDead, "returned via PR.SOCIAL dashboard")
	if err != nil || pcRet.SettledMicroUSD != 200_000 {
		t.Fatalf("RecordAccountReturn failed: %+v err=%v", pcRet, err)
	}

	sum2, _ := svc.GetSummary(ctx, 14)
	if sum2.ReturnRiskMicroUSD != 0 || sum2.WithdrawableNetMicroUSD != 500_000 {
		t.Fatalf("post-return summary mismatch: %+v", sum2)
	}

	// Record Withdraw Completed -> closes <= UTC-2 entries, leaves frozen (today+yesterday) intact
	pcW, err := svc.RecordWithdrawCompleted(ctx, 500_000, "payout #1")
	if err != nil || pcW.SettledMicroUSD != 500_000 {
		t.Fatalf("RecordWithdrawCompleted failed: %+v err=%v", pcW, err)
	}
	sum3, _ := svc.GetSummary(ctx, 14)
	if sum3.WithdrawableGrossMicroUSD != 0 || sum3.FrozenMicroUSD != 400_000 || sum3.TotalPaidOutMicroUSD != 500_000 {
		t.Fatalf("post-withdraw summary mismatch: %+v", sum3)
	}
}
