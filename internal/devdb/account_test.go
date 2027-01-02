package devdb

import (
	"errors"
	"slices"
	"testing"
)

func TestReadMySQLGrants(t *testing.T) {
	const usage = "GRANT USAGE ON *.* TO `u`@`%`"
	for name, tc := range map[string]struct {
		rows  []string
		db    string
		want  mysqlGrants
		fails bool
	}{
		"own database":      {rows: []string{usage, "GRANT ALL PRIVILEGES ON `app`.* TO `u`@`%`"}},
		"own table":         {rows: []string{usage, "GRANT SELECT, INSERT (`a`, `b`) ON `app`.`t` TO `u`@`%` WITH GRANT OPTION"}},
		"own procedure":     {rows: []string{usage, "GRANT EXECUTE ON PROCEDURE `app`.`p` TO `u`@`%`"}},
		"escaped name":      {rows: []string{"GRANT ALL PRIVILEGES ON `my\\_db`.* TO `u`@`%`"}, db: "my_db"},
		"plain underscore":  {rows: []string{"GRANT ALL PRIVILEGES ON `my_db`.* TO `u`@`%`"}, db: "my_db"},
		"escaped percent":   {rows: []string{"GRANT ALL PRIVILEGES ON `a\\%b`.* TO `u`@`%`"}, db: "a%b"},
		"backquote in name": {rows: []string{"GRANT ALL PRIVILEGES ON `a``b`.* TO `u`@`%`"}, db: "a`b"},
		"proxy":             {rows: []string{usage, "GRANT PROXY ON ``@`` TO `u`@`%` WITH GRANT OPTION"}},
		"global":            {rows: []string{"GRANT PROCESS ON *.* TO `u`@`%`"}, want: mysqlGrants{global: true}},
		"dynamic global":    {rows: []string{usage, "GRANT SYSTEM_VARIABLES_ADMIN ON *.* TO `u`@`%`"}, want: mysqlGrants{global: true}},
		"partial revoke": {
			rows: []string{"GRANT INSERT ON *.* TO `u`@`%`", "REVOKE INSERT ON `app`.* FROM `u`@`%`"},
			want: mysqlGrants{global: true},
		},
		"other database":   {rows: []string{"GRANT SELECT ON `app2`.* TO `u`@`%`"}, want: mysqlGrants{other: true}},
		"other table":      {rows: []string{"GRANT SELECT ON `app2`.`t` TO `u`@`%`"}, want: mysqlGrants{other: true}},
		"database pattern": {rows: []string{"GRANT SELECT ON `app%`.* TO `u`@`%`"}, want: mysqlGrants{other: true}},
		"keyword in names": {rows: []string{"GRANT SELECT ON `x ON y TO z`.* TO `u`@`%`"}, want: mysqlGrants{other: true}},
		"roles":            {rows: []string{usage, "GRANT `r`@`%`,`a TO b`@`%` TO `u`@`%`"}, want: mysqlGrants{roles: []string{"`r`@`%`,`a TO b`@`%`"}}},
		"unknown row":      {rows: []string{"ALLOW x"}, fails: true},
		"unknown object":   {rows: []string{"GRANT SELECT ON app TO `u`@`%`"}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			db := tc.db
			if db == "" {
				db = "app"
			}
			got, err := readMySQLGrants(tc.rows, db)
			if (err != nil) != tc.fails {
				t.Fatalf("err = %v, want failure %v", err, tc.fails)
			}
			if !tc.fails && (got.global != tc.want.global || got.other != tc.want.other || !slices.Equal(got.roles, tc.want.roles)) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestReportAccount(t *testing.T) {
	schema := []string{"CREATE TABLE t (id int)"}
	powerful := func() (string, error) { return "is a superuser", nil }
	for name, tc := range map[string]struct {
		cfg    Config
		rights func() (string, error)
		want   []string
	}{
		"powerful":   {Config{DSN: "x", SchemaSQL: schema}, powerful, []string{"is a superuser"}},
		"ordinary":   {Config{DSN: "x", SchemaSQL: schema}, func() (string, error) { return "", nil }, nil},
		"unreadable": {Config{DSN: "x", SchemaSQL: schema}, func() (string, error) { return "", errors.New("secret text") }, []string{"has rights that could not be read"}},
		"container":  {Config{SchemaSQL: schema}, powerful, nil},
		"no schema":  {Config{DSN: "x", SchemaSQL: []string{" \n"}}, powerful, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			tc.cfg.OnPowerfulAccount = func(why string) { got = append(got, why) }
			tc.cfg.reportAccount(tc.rights)
			if !slices.Equal(got, tc.want) {
				t.Errorf("reported %q, want %q", got, tc.want)
			}
		})
	}
}
