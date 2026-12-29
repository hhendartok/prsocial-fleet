package main

import (
	"context"
	"fmt"
	"os"

	"prsocial-fleet/internal/api"
	"prsocial-fleet/internal/core"
)

func main() {
	cfg, err := core.LoadBootstrapConfig(".env")
	if err != nil {
		fmt.Println("config:", err)
		os.Exit(1)
	}
	keyBytes, err := core.ParseMasterKey(cfg.VaultMasterKeyRaw)
	if err != nil {
		fmt.Println("vault key:", err)
		os.Exit(1)
	}
	vault, err := core.NewVault(keyBytes, 1)
	if err != nil {
		fmt.Println("vault:", err)
		os.Exit(1)
	}
	st, err := core.OpenStore(cfg.DBPath, vault, nil)
	if err != nil {
		fmt.Println("store:", err)
		os.Exit(1)
	}
	defer st.Close()

	// Same token source as the running app (DB, not .env)
	settings := st.GetSettings()
	token := st.GetAPIToken()
	fmt.Printf("DB settings: base=%s token_len=%d mode=%s\n", settings.PRSocialBaseURL, len(token), settings.Mode)

	client := api.NewClient(func() (string, string) {
		s := st.GetSettings()
		return s.PRSocialBaseURL, st.GetAPIToken()
	}, api.NewRateGuard(55))
	ctx := context.Background()

	// 1. Is the account actually linked on PR.SOCIAL?
	la, err := client.ListAccounts(ctx, "instagram", "", 1, 20)
	if err != nil {
		fmt.Println("ListAccounts error:", err)
	} else {
		fmt.Printf("\n=== PR.SOCIAL linked IG accounts (%d) ===\n", len(la.Accounts))
		for _, a := range la.Accounts {
			fmt.Printf("  %+v\n", a)
		}
	}

	// 2. Fetch orders for the two enabled IG services
	for _, svc := range []struct {
		ID   int64
		Name string
	}{{1, "follow"}, {2, "like"}} {
		orders, err := client.GetOrders(ctx, svc.ID, 5)
		if err != nil {
			fmt.Printf("\n=== Service #%d (%s) ERROR ===\n", svc.ID, svc.Name)
			if apiErr, ok := err.(*api.APIError); ok {
				fmt.Printf("  code=%s http=%d retry_after=%d\n", apiErr.Code, apiErr.HTTPStatus, apiErr.RetryAfter)
			} else {
				fmt.Printf("  %v\n", err)
			}
			continue
		}
		fmt.Printf("\n=== Service #%d (%s) ===\n", svc.ID, svc.Name)
		fmt.Printf("  ttl=%d orders=%d skipped=%d\n", orders.TTL, len(orders.Orders), len(orders.Skipped))
		for i, o := range orders.Orders {
			if i >= 5 {
				break
			}
			fmt.Printf("  order: id=%d account=%s url=%s reward=%.4f\n", o.OrderID, o.Account, o.URL, o.Reward)
		}
		for _, s := range orders.Skipped {
			fmt.Printf("  skipped: account=%s retry_after=%d\n", s.Account, s.RetryAfter)
		}
	}
}
