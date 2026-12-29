package api_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"prsocial-fleet/internal/api"
	"prsocial-fleet/internal/mock"
)

func TestNormalizeUsername(t *testing.T) {
	got, err := api.NormalizeUsername("instagram", "https://www.instagram.com/@My_User.01")
	if err != nil || got != "my_user.01" {
		t.Fatalf("unexpected ig norm: %q err=%v", got, err)
	}
	if _, err := api.NormalizeUsername("instagram", "bad-hyphen"); err == nil {
		t.Fatal("instagram username with hyphen must be rejected")
	}
	if _, err := api.NormalizeUsername("instagram", strings.Repeat("a", 31)); err == nil {
		t.Fatal("instagram username > 30 chars must be rejected")
	}
}

func TestClientAgainstPRSocialMock(t *testing.T) {
	igMock := mock.NewIGMockServer()
	defer igMock.Close()
	prMock := mock.NewPRSocialMockServer(igMock)
	defer prMock.Close()

	c := api.NewClient(func() (string, string) {
		return prMock.BaseURL(), prMock.DefaultToken()
	}, api.NewRateGuard(55))
	ctx := context.Background()

	// 1. Health
	h, err := c.Health(ctx)
	if err != nil || !h.OK || !h.Redis {
		t.Fatalf("health failed: %+v err=%v", h, err)
	}

	// 2. Services (no "ok" field)
	svcs, err := c.Services(ctx)
	if err != nil || len(svcs) < 2 {
		t.Fatalf("services failed: %+v err=%v", svcs, err)
	}

	// 3. Add accounts
	addRes, err := c.AddAccounts(ctx, "instagram", []api.AccountAddInput{
		{Username: "@IG_Worker_01", Country: "US"},
	})
	if err != nil || addRes.Added != 1 {
		t.Fatalf("add accounts failed: %+v err=%v", addRes, err)
	}

	// 4. Confirm post flow
	confRes, err := c.ConfirmAccounts(ctx, []string{"ig_worker_01"}, true, false)
	if err != nil || len(confRes.Accounts) != 1 || confRes.Accounts[0].State != "waiting" {
		t.Fatalf("confirm post failed: %+v err=%v", confRes, err)
	}

	// 5. service_not_for_software on comment service 103
	_, err = c.GetOrders(ctx, 103, 5)
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "service_not_for_software" {
		t.Fatalf("expected service_not_for_software, got %v", err)
	}

	// 6. GetOrders + Report (idempotent) for like service 101
	prMock.MarkAccountConfirmed("ig_worker_01")
	orders, err := c.GetOrders(ctx, 101, 5)
	if err != nil || orders.Issued != 1 {
		t.Fatalf("getOrders failed: %+v err=%v", orders, err)
	}
	rep, err := c.Report(ctx, []api.ReportItem{{OrderID: orders.Orders[0].OrderID, Account: orders.Orders[0].Account}})
	if err != nil || rep.Settled != 1 || rep.Results[0].Status != "on_check" {
		t.Fatalf("report failed: %+v err=%v", rep, err)
	}
	// Re-report idempotency
	rep2, err := c.Report(ctx, []api.ReportItem{{OrderID: orders.Orders[0].OrderID, Account: orders.Orders[0].Account}})
	if err != nil || !rep2.Results[0].OK {
		t.Fatalf("idempotent re-report failed: %+v err=%v", rep2, err)
	}

	// 7. Empty cooldown
	prMock.SetScenario(mock.ScenarioEmpty, 5, nil)
	_, err = c.GetOrders(ctx, 101, 5)
	if !errors.As(err, &apiErr) || apiErr.Code != "empty" {
		t.Fatalf("expected empty error, got %v", err)
	}
	if c.Guard().ServiceCooldownRemaining(101) <= 0 {
		t.Fatal("expected service cooldown to be active after empty")
	}

	// 8. HTTP 429 IP flood triggers global circuit breaker
	prMock.SetScenario(mock.ScenarioHTTP429, 2, nil)
	_, err = c.Services(ctx)
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != 429 {
		t.Fatalf("expected HTTP 429 error, got %v", err)
	}
	if c.Guard().Stats().Global429SecLeft <= 0 {
		t.Fatal("expected Global429 breaker active")
	}

	// 9. Dead account return_needed on unlink
	prMock.SetScenario(mock.ScenarioDeadAccount, 1, []string{"ig_worker_01"})
	// Clear 429 for unlink test by creating fresh guard
	c2 := api.NewClient(func() (string, string) {
		return prMock.BaseURL(), prMock.DefaultToken()
	}, api.NewRateGuard(55))
	unlinkRes, err := c2.UnlinkAccounts(ctx, "instagram", []string{"ig_worker_01"})
	if err != nil || len(unlinkRes.ReturnNeeded) != 1 {
		t.Fatalf("expected return_needed for dead account, got %+v err=%v", unlinkRes, err)
	}
}
