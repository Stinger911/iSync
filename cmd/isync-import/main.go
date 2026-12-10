package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/Stinger911/iSync/internal/credstore"
)

func main() {
	var pyicloud map[string]any
	if err := json.NewDecoder(os.Stdin).Decode(&pyicloud); err != nil {
		fmt.Fprintf(os.Stderr, "reading pyicloud JSON: %v\n", err)
		os.Exit(1)
	}

	appleID, _ := pyicloud["apple_id"].(string)
	accountCountry, _ := pyicloud["account_country"].(string)
	sessionID, _ := pyicloud["session_id"].(string)
	scnt, _ := pyicloud["scnt"].(string)
	sessionToken, _ := pyicloud["session_token"].(string)
	trustToken, _ := pyicloud["trust_token"].(string)
	authAttributes, _ := pyicloud["auth_attributes"].(string)
	var dsid string
	if v, ok := pyicloud["dsid"].(float64); ok {
		dsid = fmt.Sprintf("%.0f", v)
	} else if v, ok := pyicloud["dsid"].(string); ok {
		dsid = v
	}

	var serviceRoot, documentRoot string
	if ws, ok := pyicloud["webservices"].(map[string]any); ok {
		if d, ok := ws["drivews"].(map[string]any); ok {
			serviceRoot, _ = d["url"].(string)
		}
		if d, ok := ws["docws"].(map[string]any); ok {
			documentRoot, _ = d["url"].(string)
		}
	}

	var cookies map[string]string
	if c, ok := pyicloud["cookies"].(map[string]any); ok {
		cookies = make(map[string]string, len(c))
		for k, v := range c {
			if s, ok := v.(string); ok {
				s = strings.Trim(s, "\"'")
				cookies[k] = s
			}
		}
	}
	cookiesRaw, _ := json.Marshal(cookies)

	state := map[string]any{
		"apple_id":        strings.ToLower(appleID),
		"client_id":       "",
		"session_id":      sessionID,
		"scnt":            scnt,
		"session_token":   sessionToken,
		"trust_token":     trustToken,
		"account_country": accountCountry,
		"dsid":            dsid,
		"auth_attributes": authAttributes,
		"service_root":    serviceRoot,
		"document_root":   documentRoot,
	}
	stateRaw, _ := json.Marshal(state)

	creds := credstore.Credentials{
		AppleID:       appleID,
		SessionCookie: cookies["aasp"],
		TrustToken:    trustToken,
		Extra: map[string]string{
			"session": string(stateRaw),
			"cookies": string(cookiesRaw),
		},
	}

	var pass []byte
	if envPass := os.Getenv("ISYNC_MASTER_PASSPHRASE"); envPass != "" {
		pass = []byte(envPass)
	} else {
		fmt.Fprint(os.Stderr, "Master passphrase for credential file: ")
		var err error
		if term.IsTerminal(int(os.Stdin.Fd())) {
			pass, err = term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
		} else {
			pass, err = term.ReadPassword(int(os.Stderr.Fd()))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "reading passphrase: %v\n", err)
			os.Exit(1)
		}
	}

	credPath, err := credstore.DefaultPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "credential path: %v\n", err)
		os.Exit(1)
	}
	if err := credstore.Save(credPath, string(pass), creds); err != nil {
		fmt.Fprintf(os.Stderr, "saving credentials: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Wrote", credPath)
}
