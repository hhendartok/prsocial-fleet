package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/core"
)

func main() {
	raw := os.Getenv("IG_COOKIE_TEST")
	if raw == "" {
		fmt.Println("set IG_COOKIE_TEST env var with the cookie string")
		os.Exit(1)
	}
	cookies, err := account.ParseIGCookies(raw)
	if err != nil {
		fmt.Println("PARSE ERROR:", err)
		os.Exit(1)
	}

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

	ctx := context.Background()
	acc, err := st.GetAccount(ctx, 5)
	if err != nil {
		fmt.Println("get account:", err)
		os.Exit(1)
	}
	fmt.Printf("BEFORE: @%s status=%s confirm=%s link=%s pr_check=%s\n",
		acc.Username, acc.LocalStatus, acc.IGConfirmState, acc.PRLinkStatus, acc.PRCheckStatus)

	plain, err := json.Marshal(cookies)
	if err != nil {
		fmt.Println("marshal:", err)
		os.Exit(1)
	}
	enc, err := st.Vault().EncryptBytes(plain)
	if err != nil {
		fmt.Println("encrypt:", err)
		os.Exit(1)
	}

	acc.CookiesEnc = enc
	acc.HasCookies = true
	acc.LocalStatus = "idle" // confirmed + valid session -> idle
	acc.RestUntil = nil
	acc.LikeCooldownUntil = nil
	acc.FollowCooldownUntil = nil
	acc.LastError = ""
	if err := st.UpdateAccount(ctx, acc); err != nil {
		fmt.Println("update:", err)
		os.Exit(1)
	}
	fmt.Printf("AFTER:  @%s status=%s confirm=%s link=%s (new cookie encrypted & stored, cooldowns cleared)\n",
		acc.Username, acc.LocalStatus, acc.IGConfirmState, acc.PRLinkStatus)
}
