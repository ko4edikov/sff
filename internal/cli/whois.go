package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/illiakochedykov/sff/pkg/auth"
	"github.com/illiakochedykov/sff/pkg/sfapi"
)

// whoisIDRe matches 15- or 18-character user (005) and organization (00D) IDs.
var whoisIDRe = regexp.MustCompile(`\b(?:005|00D)[A-Za-z0-9]{12}(?:[A-Za-z0-9]{3})?\b`)

// whoisPairRe matches the "<userId>/<orgId>" form used in Apex exception emails.
var whoisPairRe = regexp.MustCompile(`\b(005[A-Za-z0-9]{12}(?:[A-Za-z0-9]{3})?)\s*/\s*(00D[A-Za-z0-9]{12}(?:[A-Za-z0-9]{3})?)\b`)

// whoisOrg is an org ID and the stored connections that point at it.
type whoisOrg struct {
	ID          string             `json:"id"`
	Connections []*auth.OrgSummary `json:"connections"`
}

// whoisUser is a user ID and what the org knows about it. OrgID is the org the
// ID was mentioned with ("" when none was).
type whoisUser struct {
	ID       string `json:"id"`
	OrgID    string `json:"orgId,omitempty"`
	Org      string `json:"org,omitempty"` // alias or username of the connection queried
	Name     string `json:"name,omitempty"`
	Username string `json:"username,omitempty"`
	Email    string `json:"email,omitempty"`
	Profile  string `json:"profile,omitempty"`
	IsActive *bool  `json:"isActive,omitempty"`
	Error    string `json:"error,omitempty"`
}

func newWhoisCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "whois [id | userId/orgId | text]...",
		Short: "Identify an org and user by their Salesforce IDs",
		Long: "Find which stored connection an org ID (00D…) belongs to, and look up the name\n" +
			"of a user ID (005…) in that org. Accepts the \"userId/orgId\" pair from Apex\n" +
			"exception emails as is; with no arguments it reads stdin and picks the IDs out\n" +
			"of any text, so a whole email can be piped in.\n\n" +
			"Org IDs are matched locally, without network access. A user is looked up in the\n" +
			"org it is paired with, else the first org ID given, else the default org;\n" +
			"-o overrides this.",
		Example: "  sff whois 005000000000001/00D000000000001\n" +
			"  sff whois 00D000000000001\n" +
			"  sff whois 005000000000001 -o my-sandbox\n" +
			"  pbpaste | sff whois",
		RunE: func(cmd *cobra.Command, args []string) error {
			text := strings.Join(args, " ")
			if len(args) == 0 {
				if stdinIsTerminal() {
					return fmt.Errorf("give an org ID, a user ID or userId/orgId, or pipe text to stdin")
				}
				data, err := io.ReadAll(os.Stdin)
				if err != nil {
					return fmt.Errorf("read stdin: %w", err)
				}
				text = string(data)
			}
			return runWhois(cmd.Context(), text, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	addTargetOrgFlag(cmd)
	return cmd
}

func runWhois(ctx context.Context, text string, asJSON bool) error {
	orgIDs, users := parseWhois(text)
	if len(orgIDs) == 0 && len(users) == 0 {
		return fmt.Errorf("no org (00D…) or user (005…) IDs found in the input")
	}
	stored, err := auth.ListOrgs()
	if err != nil {
		return err
	}

	orgs := make([]whoisOrg, 0, len(orgIDs))
	failed := false
	for _, id := range orgIDs {
		conns := connectionsFor(stored, id)
		failed = failed || len(conns) == 0
		orgs = append(orgs, whoisOrg{ID: id, Connections: conns})
	}
	for i := range users {
		if err := lookupWhoisUser(ctx, &users[i], stored); err != nil {
			users[i].Error = err.Error()
			failed = true
		}
	}

	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(struct {
			Orgs  []whoisOrg  `json:"orgs"`
			Users []whoisUser `json:"users"`
		}{orgs, users})
	} else {
		err = printWhois(os.Stdout, orgs, users)
	}
	if err != nil {
		return err
	}
	if failed {
		return &ExitError{Code: 1}
	}
	return nil
}

// parseWhois extracts the distinct org and user IDs from text, in order of
// appearance, assigning each user the org it is paired with ("user/org") or
// else the first org mentioned.
func parseWhois(text string) (orgIDs []string, users []whoisUser) {
	users = []whoisUser{}
	seen := map[string]bool{}
	addUser := func(id, orgID string) {
		if key := id[:15] + "/" + orgID; !seen[key] {
			seen[key] = true
			users = append(users, whoisUser{ID: id, OrgID: orgID})
		}
	}
	var userIDs []string
	for _, id := range whoisIDRe.FindAllString(text, -1) {
		if seen[id[:15]] {
			continue
		}
		seen[id[:15]] = true
		if strings.HasPrefix(id, "00D") {
			orgIDs = append(orgIDs, id)
		} else {
			userIDs = append(userIDs, id)
		}
	}
	paired := map[string]bool{}
	for _, m := range whoisPairRe.FindAllStringSubmatch(text, -1) {
		paired[m[1][:15]] = true
		addUser(m[1], m[2])
	}
	for _, id := range userIDs {
		if paired[id[:15]] {
			continue
		}
		orgID := ""
		if len(orgIDs) > 0 {
			orgID = orgIDs[0]
		}
		addUser(id, orgID)
	}
	return orgIDs, users
}

// connectionsFor returns the stored orgs with the given 15- or 18-character ID.
// The first 15 characters identify the org; the rest is a case checksum.
func connectionsFor(stored []*auth.OrgSummary, id string) []*auth.OrgSummary {
	conns := []*auth.OrgSummary{}
	for _, o := range stored {
		if len(o.OrgID) >= 15 && o.OrgID[:15] == id[:15] {
			conns = append(conns, o)
		}
	}
	return conns
}

// lookupWhoisUser fills u from the org it belongs to. When several connections
// point at that org they are tried in turn, since some may have expired.
func lookupWhoisUser(ctx context.Context, u *whoisUser, stored []*auth.OrgSummary) error {
	targets := []string{targetOrg}
	if targetOrg == "" && u.OrgID != "" {
		targets = nil
		for _, o := range connectionsFor(stored, u.OrgID) {
			targets = append(targets, o.Username)
		}
		if len(targets) == 0 {
			return fmt.Errorf("no stored connection to org %s (use -o to look in another org)", u.OrgID)
		}
	}
	var err error
	for _, target := range targets {
		if err = queryWhoisUser(ctx, u, target); err == nil {
			return nil
		}
	}
	return err
}

func queryWhoisUser(ctx context.Context, u *whoisUser, target string) error {
	org, err := auth.Resolve(target)
	if err != nil {
		return err
	}
	u.Org = org.Alias
	if u.Org == "" {
		u.Org = org.Username
	}
	// u.ID is alphanumeric (see whoisIDRe), so it is safe to inline.
	recs, _, err := sfapi.New(org).Query(ctx,
		"SELECT Name, Username, Email, IsActive, Profile.Name FROM User WHERE Id = '"+u.ID+"'")
	if err != nil {
		return fmt.Errorf("%s: %w", u.Org, err)
	}
	if len(recs) == 0 {
		return fmt.Errorf("user not found in %s", u.Org)
	}
	var r struct {
		Name     string
		Username string
		Email    string
		IsActive bool
		Profile  *struct{ Name string }
	}
	if err := json.Unmarshal(recs[0], &r); err != nil {
		return fmt.Errorf("parse user: %w", err)
	}
	u.Name, u.Username, u.Email, u.IsActive = r.Name, r.Username, r.Email, &r.IsActive
	if r.Profile != nil {
		u.Profile = r.Profile.Name
	}
	return nil
}

// printWhois writes one labelled block per connection and per user, separated
// by blank lines. Empty values are omitted.
func printWhois(w io.Writer, orgs []whoisOrg, users []whoisUser) error {
	var blocks []string
	block := func(pairs ...string) {
		var b strings.Builder
		for i := 0; i < len(pairs); i += 2 {
			if pairs[i+1] != "" {
				fmt.Fprintf(&b, "%-12s %s\n", pairs[i], pairs[i+1])
			}
		}
		blocks = append(blocks, b.String())
	}
	for _, o := range orgs {
		if len(o.Connections) == 0 {
			block("Org ID", o.ID, "Error", "no stored connection")
		}
		for _, c := range o.Connections {
			username := ""
			if len(c.Aliases) == 0 {
				username = c.Username // nothing else names the connection
			}
			block("Org ID", o.ID, "Alias", strings.Join(c.Aliases, ","), "Username", username,
				"Type", orgType(c), "Instance URL", c.InstanceURL)
		}
	}
	for _, u := range users {
		if u.Error != "" {
			block("User ID", u.ID, "Error", u.Error)
			continue
		}
		org := ""
		if u.OrgID == "" || targetOrg != "" {
			org = u.Org // not evident from the org blocks above
		}
		active := ""
		if u.IsActive != nil {
			active = fmt.Sprint(*u.IsActive)
		}
		block("User ID", u.ID, "Org", org, "Name", u.Name, "Username", u.Username,
			"Email", u.Email, "Profile", u.Profile, "Active", active)
	}
	_, err := io.WriteString(w, strings.Join(blocks, "\n"))
	return err
}
