package sellerapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbconnector "github.com/SORNISITH/db-connector"
	dbtable "github.com/SORNISITH/db-table"
	"github.com/gin-gonic/gin"
)

type headerAuth struct{}

func (headerAuth) CurrentUser(c *gin.Context) (authapi.User, bool) {
	id := c.GetHeader("X-User")
	return authapi.User{ID: id}, id != ""
}
func (headerAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }
func (a headerAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.CurrentUser(c); !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func eachDatabase(t *testing.T, test func(t *testing.T, config Config)) {
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			prefix := fmt.Sprintf("seller_test_%d_", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				for _, table := range []string{"shops", "money"} {
					if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + prefix + table); err != nil {
						t.Error(err)
					}
				}
				db.Close()
			})
			test(t, Config{DB: db.DB, Dialect: name, TablePrefix: prefix})
		})
	}
}

func TestFee(t *testing.T) {
	gin.SetMode(gin.TestMode)
	eachDatabase(t, func(t *testing.T, config Config) {
		ctx, r, sells := t.Context(), gin.New(), map[string]bool{}
		config.Router, config.Auth, config.Fee, config.Credit = r, headerAuth{}, 300, 500
		config.Admin = func(c *gin.Context) {
			if c.GetHeader("X-User") != "boss" {
				c.AbortWithStatus(http.StatusForbidden)
			}
		}
		config.Drafts = true
		config.OnChange = func(_ context.Context, s Shop) error { sells[s.ID] = s.Sells; return nil }
		config.TopUp = func(_ context.Context, s Shop, cents int64) (string, error) {
			return fmt.Sprint("/pay/", s.Slug, cents), nil
		}
		m := New(config)
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		do := func(user, method, path, body string, status int, into any) {
			t.Helper()
			q := httptest.NewRequest(method, "/api/sellers"+path, strings.NewReader(body))
			q.Header.Set("X-User", user)
			w := httptest.NewRecorder()
			if r.ServeHTTP(w, q); w.Code != status {
				t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
			}
			if into != nil {
				if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
					t.Fatal(err)
				}
			}
		}
		tx := func(fn func(tx *sql.Tx) error) {
			t.Helper()
			if err := dbtable.Tx(ctx, config.DB, fn); err != nil {
				t.Fatal(err)
			}
		}
		var ann Shop
		see := func(balance int64, open bool) {
			t.Helper()
			if s, err := m.Refresh(ctx, "ann"); err != nil || s.Balance != balance || s.Sells != open || sells["ann"] != open {
				t.Fatalf("balance %d, sells %v, want %d %v: %v", s.Balance, s.Sells, balance, open, err)
			}
		}

		do("", "GET", "/me", "", 401, nil)
		do("ann", "GET", "/me", "", 404, nil)
		do("ann", "PUT", "/me", `{"name":"Ann & Co","phone":"012"}`, 400, nil)
		shop := `{"name":"Ann & Co","phone":"012","province":"Kampot","near_cents":100,"far_cents":200,"status":"open","fee":0,"balance":999}`
		if do("ann", "PUT", "/me", shop, 200, &ann); ann.Status != Waiting || ann.Fee != 300 || ann.Balance != 0 || ann.Slug != "ann-co" || ann.Sells {
			t.Fatalf("a seller decides about the fee: %+v", ann)
		}
		do("ann", "GET", "/shops/ann-co", "", 404, nil)
		do("ann", "PUT", "/admin/ann", `{"status":"open"}`, 403, nil)
		do("boss", "PUT", "/admin/ann", `{"status":"rich"}`, 400, nil)
		m.config.OnOpen = func(_ context.Context, s Shop) error { return Refuse(s.ID + " sent no document") }
		do("boss", "PUT", "/admin/ann", `{"status":"open"}`, 400, nil)
		do("boss", "PUT", "/admin/ann", `{"status":"waiting"}`, 200, nil)
		m.config.OnOpen = nil
		do("boss", "PUT", "/admin/ann", `{"status":"open"}`, 200, nil)
		do("ann", "PUT", "/me", strings.Replace(shop, "Kampot", "Kep", 1), 200, &ann)
		if ann.Status != Open || ann.Province != "Kep" || ann.Slug != "ann-co" {
			t.Fatalf("%+v", ann)
		}
		do("ann", "PUT", "/me", strings.Replace(shop, "Kampot", "Kep", 1), 200, nil) // the same again
		var public map[string]any
		if do("", "GET", "/shops/ann-co", "", 200, &public); public["balance"] != nil || public["account"] != nil {
			t.Error("buyers see too much: ", public)
		}
		do("bob", "PUT", "/me", shop, 200, &ann)
		if ann.Slug != "ann-co-2" {
			t.Error(ann.Slug)
		}

		see(0, true)
		for range 2 {
			tx(func(tx *sql.Tx) error { return m.Charge(ctx, tx, "ann", "o1", 1250) }) // 37.5 -> 38
		}
		see(-38, true)
		tx(func(tx *sql.Tx) error {
			return errors.Join(m.Charge(ctx, tx, "ann", "o2", 20_000), m.Charge(ctx, tx, "nobody", "o3", 20_000), m.Add(ctx, tx, Entry{ID: "coupon:o2", ShopID: "ann", Kind: "coupon", Ref: "o2", Cents: 100}))
		})
		see(-538, false)
		for range 2 {
			tx(func(tx *sql.Tx) error { return m.Back(ctx, tx, "ann", "o2") })
		}
		see(-38, true)
		tx(func(tx *sql.Tx) error { return m.Back(ctx, tx, "ann", "never") })
		if income, err := m.Income(ctx, time.Now().Add(-time.Hour)); err != nil || income != 38 {
			t.Error("income ", income, err)
		}
		do("ann", "POST", "/admin/ann/money", `{"cents":5000}`, 403, nil)
		do("boss", "POST", "/admin/ann/money", `{"cents":5000,"note":"cash"}`, 200, nil)
		see(4962, true)
		do("boss", "PUT", "/admin/ann", `{"status":"blocked","reason":"fake goods","fee":100}`, 200, nil)
		see(4962, false)
		// A fee on hold: another shop, so the numbers of ann stay.
		if _, err := m.Save(ctx, Shop{ID: "hal", Name: "Hal", Phone: "1", Province: "Kep"}); err != nil {
			t.Fatal(err)
		}
		hal := func(step string, balance int64, sells bool) {
			t.Helper()
			if s, err := m.Shop(ctx, "hal"); err != nil || s.Balance != balance || s.Sells != sells {
				t.Error(step, s.Balance, s.Sells, err)
			}
		}
		if _, err := m.Set(ctx, "hal", Open, "", 1000); err != nil {
			t.Fatal(err)
		}
		if err := m.Add(ctx, nil, Entry{ID: "h", ShopID: "hal", Kind: "topup", Cents: 100}); err != nil {
			t.Fatal(err)
		}
		tx(func(tx *sql.Tx) error { return m.ChargeLater(ctx, tx, "hal", "h1", 900_000, time.Hour) })
		hal("on hold", -89_900, true)
		tx(func(tx *sql.Tx) error { return m.Back(ctx, tx, "hal", "h1") })
		hal("cancelled", 100, true)
		tx(func(tx *sql.Tx) error { return m.ChargeLater(ctx, tx, "hal", "h2", 900_000, time.Hour) })
		if err := m.EndHolds(ctx); err != nil {
			t.Fatal(err)
		}
		hal("too early", -89_900, true)
		tx(func(tx *sql.Tx) error { return m.Charge(ctx, tx, "hal", "h2", 900_000) })
		hal("accepted", -89_900, false)
		if err := m.Add(ctx, nil, Entry{ID: "h3", ShopID: "hal", Kind: "topup", Cents: 90_000}); err != nil {
			t.Fatal(err)
		}
		tx(func(tx *sql.Tx) error { return m.ChargeLater(ctx, tx, "hal", "h4", 900_000, -time.Second) })
		if err := m.EndHolds(ctx); err != nil {
			t.Fatal(err)
		}
		hal("a day later", -89_900, false)
		tx(func(tx *sql.Tx) error { return m.Charge(ctx, tx, "ann", "o4", 10_000) })
		see(4862, false)
		var lines []Entry
		if do("ann", "GET", "/me/money", "", 200, &lines); len(lines) != 6 {
			t.Error(lines)
		}
		var page struct{ URL string }
		if do("ann", "POST", "/me/topup", `{"cents":1000}`, 200, &page); page.URL != "/pay/ann-co1000" {
			t.Error(page)
		}
		do("ann", "POST", "/me/topup", `{"cents":-5}`, 400, nil)
		var all struct {
			Shops  []Shop
			Income int64
		}
		if do("boss", "GET", "/admin?q=ANN&status=blocked", "", 200, &all); len(all.Shops) != 1 || all.Shops[0].Balance != 4862 || all.Income != 180_138 {
			t.Error(all)
		}
		do("boss", "PUT", "/admin/ann", `{"status":"blocked"}`, 200, nil)
		if s, err := m.Shop(ctx, "ann"); err != nil || s.Fee != 100 {
			t.Error("the own fee is lost: ", s.Fee, err)
		}

		// Products first: a draft is not public, all details make it wait for the Admin.
		var dan Shop
		for range 2 {
			if do("dan", "POST", "/me/start", `{"name":" Dan "}`, 200, &dan); dan.Status != Draft || dan.Name != "Dan" || dan.Sells {
				t.Fatalf("%+v", dan)
			}
		}
		if _, known := sells["dan"]; !known || sells["dan"] {
			t.Error("the products of a draft are not hidden")
		}
		do("", "GET", "/shops/"+dan.Slug, "", 404, nil)
		do("dan", "PUT", "/me", `{"name":"Dan"}`, 400, nil)
		if do("dan", "GET", "/me", "", 200, &dan); dan.Status != Draft {
			t.Error("a draft without details waits: ", dan.Status)
		}
		if do("dan", "PUT", "/me", strings.Replace(shop, "Ann & Co", "Dan Phones", 1), 200, &dan); dan.Status != Waiting || dan.Slug != "dan-phones" {
			t.Errorf("%+v", dan)
		}
		do("nobody", "PUT", "/me/pictures", `{"image":"/a.png"}`, 404, nil)
		do("dan", "PUT", "/me/pictures", `{"image":"javascript:x"}`, 400, nil)
		do("dan", "PUT", "/me/pictures", `{"cover":"/c.png"}`, 200, nil)
		if do("dan", "PUT", "/me/pictures", `{"image":"/a.png"}`, 200, &dan); dan.Image != "/a.png" || dan.Cover != "/c.png" || dan.Name == "" {
			t.Errorf("pictures: %+v", dan)
		}
		if do("dan", "POST", "/me/start", `{}`, 200, &dan); dan.Status != Waiting {
			t.Error("start changed a shop")
		}
		if do("boss", "GET", "/admin?q=dan-phones", "", 200, &all); len(all.Shops) != 1 || all.Shops[0].ID != "dan" {
			t.Error("search by address: ", all.Shops)
		}
	})
}
