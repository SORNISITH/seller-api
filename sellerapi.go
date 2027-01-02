// Package sellerapi:
//
//	sellers := sellerapi.New(sellerapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Fee: 300, Credit: 500, Admin: perms.Require("sellers", "manage")})
//	err := sellers.Init()
//	err = sellers.Charge(ctx, tx, order.SellerID, order.ID, order.SubtotalCents) // the fee, in the transaction of the order
//	err = sellers.Back(ctx, tx, order.SellerID, order.ID)                        // the order is cancelled
//
// Routes: GET PUT /api/sellers/me  GET POST /api/sellers/me/shops  PUT /api/sellers/me/shop  GET /api/sellers/me/money  POST /api/sellers/me/topup  GET /api/sellers/shops/:id  /api/sellers/admin
// Custom: Config{Open: true, Check: checkAccount, TopUp: khqrPage, OnChange: showProducts, UI: sellerui.New(sellerui.Config{})}
package sellerapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
	"github.com/gin-gonic/gin"
)

// Status of a shop.
const (
	Draft   = "draft"   // the seller adds products and has not applied yet, see Config.Drafts
	Waiting = "waiting" // nobody has looked at it yet
	Open    = "open"
	Blocked = "blocked"
)

// Shop [Public]: one seller; buyers pay to Account, not to you.
type Shop struct {
	ID        string `json:"id" db:"id,key,size=191"` // user ID of the seller; "USER~2" for the second shop, see OwnerOf
	User      string `json:"user" db:"-"`             // user ID of the seller, the same for all shops of a person
	Slug      string `json:"slug" db:"slug,size=191,unique"`
	Name      string `json:"name" db:"name,size=100"`
	About     string `json:"about" db:"about,size=2000"`
	Phone     string `json:"phone" db:"phone,size=30"`
	Image     string `json:"image" db:"image,size=1000"`
	Cover     string `json:"cover" db:"cover,size=1000"`       // wide picture on top of the page of the shop
	Province  string `json:"province" db:"province,size=100"`  // things are sent from here
	Address   string `json:"address" db:"address,size=300"`    // everybody sees it
	MapLink   string `json:"map_link" db:"map_link,size=500"`  // "https://maps.app.goo.gl/...", "" = Google Maps looks for the address
	Account   string `json:"account" db:"account,size=600"`    // "ann_shop@aclb", or the text of a KHQR; "" = no online payment
	PayName   string `json:"pay_name" db:"pay_name,size=25"`   // "Ann Shop", name of the bank account
	Payout    string `json:"payout" db:"payout,size=30"`       // "000133879", ABA account: the bank splits a payment, see Config.Payout
	NoCash    bool   `json:"no_cash" db:"no_cash"`             // true = no payment at the door
	NearCents int64  `json:"near_cents" db:"near_cents"`       // delivery inside the province
	FarCents  int64  `json:"far_cents" db:"far_cents"`         // delivery to other provinces
	FreeCents int64  `json:"free_cents" db:"free_cents"`       // free delivery from this price, 0 = never
	Status    string `json:"status" db:"status,size=10,index"` // Draft, Waiting, Open or Blocked
	Fee       int64  `json:"fee" db:"fee"`                     // own fee of this shop, 250 = 2.5 %; -1 = Config.Fee
	Reason    string `json:"reason" db:"reason,size=500"`      // why it is blocked, the seller reads it
	CreatedAt int64  `json:"created_at" db:"created_at,index"` // milliseconds
	MapURL    string `json:"map_url" db:"-"`                   // link to Google Maps, "" without an address
	Orders    int64  `json:"orders" db:"-"`                    // from Config.Count, only for you
	Cancelled int64  `json:"cancelled" db:"-"`                 // orders that the shop cancelled
	Got       int64  `json:"got" db:"-"`                       // cancelled orders that the buyer still got: no fee for you
	Verified  bool   `json:"verified" db:"-"`                  // from Config.Count: you have seen the ID of the owner
	Own       bool   `json:"own" db:"-"`                       // from Config.Count: one of your own shops
	Balance   int64  `json:"balance" db:"-"`                   // money of the shop at you, below zero = a debt
	Sells     bool   `json:"sells" db:"-"`                     // open and enough balance
}

// Entry [Public]: one line of the money of a shop.
type Entry struct {
	ID        string `json:"id" db:"id,key,size=191"` // "fee:ORDER", the same ID is saved once
	ShopID    string `json:"-" db:"shop_id,size=191,index"`
	Kind      string `json:"kind" db:"kind,size=20"` // "fee" | "back" | "topup" | "coupon" | "split" | "change"
	Ref       string `json:"ref" db:"ref,size=191,index"`
	Cents     int64  `json:"cents" db:"cents"` // below zero = the shop pays you
	Note      string `json:"note" db:"note,size=500"`
	CreatedAt int64  `json:"created_at" db:"created_at,index"`
	Hold      int64  `json:"-" db:"hold,index"` // milliseconds; until then this line does not hide products
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router      gin.IRouter                                                       // r, or nil -> no routes
	Auth        authapi.Authenticator                                             // required with Router
	DB          *sql.DB                                                           // required
	Dialect     string                                                            // "sqlite" (default) | "postgres" | "mysql"
	TablePrefix string                                                            // "nz_seller_" (default)
	Prefix      string                                                            // "/api/sellers" (default)
	Fee         int64                                                             // 300 = 3 % of the goods; 0 (default) no fee
	Credit      int64                                                             // 500: a shop sells until its balance is -5.00; 0 (default): it pays before the first fee
	Currency    string                                                            // "USD" (default), in cents; "KHR" in riel
	Payout      bool                                                              // true -> shops give an ABA account, a bank like PayWay splits each payment
	Open        bool                                                              // true -> a new shop is open at once; false (default): the Admin opens it
	Drafts      bool                                                              // true -> POST /me/start makes a Draft: products first, details later
	Shops       int                                                               // 5: shops of one person, 1 (default), 50 at most; more than 1 needs Drafts
	Check       func(ctx context.Context, shop *Shop) error                       // checks Account; an Error is shown to the seller
	OnOpen      func(ctx context.Context, shop Shop) error                        // before the Admin opens a shop: an Error stops it
	TopUp       func(ctx context.Context, shop Shop, cents int64) (string, error) // returns the page where the seller pays you; nil -> only by the Admin
	OnChange    func(ctx context.Context, shop Shop) error                        // shows or hides the products of the shop, see shop.Sells
	Count       func(ctx context.Context, shops []Shop) error                     // fills Orders, Cancelled, Got, Verified and Own of the list for the Admin
	Admin       gin.HandlerFunc                                                   // perms.Require("sellers", "manage"); nil -> no admin routes
	UI          Frontend                                                          // sellerui.New(sellerui.Config{}), or nil -> no pages
	Logger      *slog.Logger                                                      // slog.Default() (default)
}

// Frontend [Interface]: mounts the pages for sellers and for you.
type Frontend interface {
	Mount(router gin.IRouter, api, login, currency string, fee, credit int64, topUp, payout, admin bool) error
}

// Error [Public]: a message for the user with its HTTP status.
type Error struct {
	Status  int
	Message string
}

// Error [Public]: returns the message.
func (e *Error) Error() string { return e.Message }

// Refuse [Public]: makes an error that the seller can read.
func Refuse(message string) error { return &Error{http.StatusBadRequest, message} }

// ErrNotFound [Public]: there is no such shop.
var ErrNotFound error = &Error{http.StatusNotFound, "shop not found"}

// Module [Public]: shops of sellers, their balance and your fee.
type Module struct {
	config Config
	shops  dbtable.Table[Shop]
	money  dbtable.Table[Entry]
	pays   dbtable.Table[Account]
}

// New [Public]: creates the module.
func New(config Config) *Module {
	for value, fallback := range map[*string]string{&config.Dialect: "sqlite", &config.TablePrefix: "nz_seller_", &config.Prefix: "/api/sellers", &config.Currency: "USD"} {
		if *value == "" {
			*value = fallback
		}
	}
	config.Shops = max(config.Shops, 1)
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Module{config, dbtable.Table[Shop]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "shops"}, dbtable.Table[Entry]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "money"}, dbtable.Table[Account]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "accounts"}}
}

// Init [Public]: creates the tables and mounts the routes.
func (m *Module) Init() error {
	c := m.config
	if c.DB == nil || c.Router != nil && c.Auth == nil {
		return errors.New("seller-api: DB is required, and Auth with Router")
	}
	if c.Fee < 0 || c.Fee > 10_000 || c.Credit < 0 {
		return errors.New("seller-api: Fee must be 0 to 10000 (100 %), Credit 0 or more")
	}
	if c.Shops > maxShops || c.Shops > 1 && !c.Drafts {
		return fmt.Errorf("seller-api: Shops must be 1 to %d, more than 1 needs Drafts", maxShops)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := errors.Join(m.shops.Sync(ctx), m.money.Sync(ctx), m.pays.Sync(ctx)); err != nil {
		return fmt.Errorf("seller-api: %w", err)
	}
	if c.Router == nil {
		return nil
	}
	return m.mount()
}

var spaces = regexp.MustCompile(`[^\p{L}\p{M}\p{N}]+`)

// check [Private]: checks the texts and prices of a shop.
func (m *Module) check(ctx context.Context, s *Shop) error {
	for _, f := range []struct {
		name string
		text *string
		most int
		need bool
	}{{"name", &s.Name, 100, true}, {"phone", &s.Phone, 30, true}, {"about", &s.About, 2000, false}, {"image", &s.Image, 1000, false}, {"cover", &s.Cover, 1000, false}, {"province", &s.Province, 100, true}, {"address", &s.Address, 300, false}, {"Google Maps link", &s.MapLink, 500, false}, {"account", &s.Account, 600, false}, {"ABA account", &s.Payout, 30, false}, {"name of the account", &s.PayName, 25, s.Account != "" && !strings.HasPrefix(s.Account, "000201")}} {
		*f.text = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(*f.text, ""), "\x00", ""))
		if f.need && *f.text == "" {
			return Refuse(f.name + " is required")
		}
		if len([]rune(*f.text)) > f.most {
			return Refuse(fmt.Sprintf("%s: %d characters at most", f.name, f.most))
		}
	}
	for _, image := range []string{s.Image, s.Cover} {
		if !isImage(image) {
			return Refuse("an image must start with https:// or /")
		}
	}
	if !isMap(s.MapLink) {
		return Refuse("This is not a link of Google Maps.")
	}
	if strings.Trim(s.Payout, "0123456789") != "" {
		return Refuse("ABA account: only digits")
	}
	if s.NoCash && !m.Online(*s) {
		return Refuse("without cash you need an account for online payments")
	}
	for _, cents := range []int64{s.NearCents, s.FarCents, s.FreeCents} {
		if cents < 0 || cents > 1_000_000_000 {
			return Refuse("wrong delivery price")
		}
	}
	if m.config.Check != nil {
		return m.config.Check(ctx, s)
	}
	return nil
}

// Save [Public]: creates or changes the shop of a user; Status, Fee and Reason stay, only Set changes them.
func (m *Module) Save(ctx context.Context, in Shop) (Shop, error) {
	if in.ID == "" {
		return in, errors.New("seller-api: the ID of the user is required")
	}
	if err := m.check(ctx, &in); err != nil {
		return in, err
	}
	if err := m.apply(ctx, in); err != nil {
		return in, err
	}
	if err := m.keep(ctx, in); err != nil {
		return in, err
	}
	n, err := m.shops.Exec(ctx, "UPDATE {t} SET name = ?, about = ?, phone = ?, image = ?, cover = ?, province = ?, address = ?, map_link = ?, account = ?, pay_name = ?, payout = ?, no_cash = ?, near_cents = ?, far_cents = ?, free_cents = ? WHERE id = ?",
		in.Name, in.About, in.Phone, in.Image, in.Cover, in.Province, in.Address, in.MapLink, in.Account, in.PayName, in.Payout, in.NoCash, in.NearCents, in.FarCents, in.FreeCents, in.ID)
	if err != nil {
		return in, err
	}
	if n == 0 { // new, or MySQL says that nothing is different
		found, err := m.shops.Find(ctx, "WHERE id = ?", in.ID)
		if err != nil {
			return in, err
		}
		if len(found) == 0 {
			in.Status, in.Fee, in.Reason, in.CreatedAt = Waiting, -1, "", time.Now().UnixMilli()
			if m.config.Open {
				in.Status = Open
			}
			if in.Slug, err = m.slug(ctx, in.Name); err != nil {
				return in, err
			}
			if err := m.shops.Insert(ctx, in); err != nil {
				return in, err
			}
		}
	}
	return m.Refresh(ctx, in.ID)
}

// isImage [Private]: tells if this can be the address of a picture, or none.
func isImage(s string) bool {
	return s == "" || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "https://")
}

// Pictures [Public]: changes the logo and the cover of a shop, nil = as before.
func (m *Module) Pictures(ctx context.Context, id string, image, cover *string) (Shop, error) {
	s, err := m.Shop(ctx, id)
	if err != nil {
		return s, err
	}
	for from, to := range map[*string]*string{image: &s.Image, cover: &s.Cover} {
		if from == nil {
			continue
		}
		if !isImage(*from) || len(*from) > 1000 || strings.ContainsAny(*from, "\x00\"()\\") {
			return s, Refuse("an image must start with https:// or /")
		}
		*to = *from
	}
	_, err = m.shops.Exec(ctx, "UPDATE {t} SET image = ?, cover = ? WHERE id = ?", s.Image, s.Cover, id)
	return s, err
}

// Start [Public]: makes a Draft for a user who wants to add products first, or returns the shop that is there.
func (m *Module) Start(ctx context.Context, userID, name string) (Shop, error) {
	if userID == "" {
		return Shop{}, errors.New("seller-api: the ID of the user is required")
	}
	if old, err := m.Shop(ctx, userID); !errors.Is(err, ErrNotFound) {
		return old, err
	}
	return m.start(ctx, Shop{ID: userID, Name: name})
}

// start [Private]: saves a new Draft.
func (m *Module) start(ctx context.Context, draft Shop) (Shop, error) {
	letters := []rune(strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(draft.Name, ""), "\x00", "")))
	if draft.Name = strings.TrimSpace(string(letters[:min(len(letters), 100)])); draft.Name == "" {
		draft.Name = "My shop"
	}
	// The address is made from the real name later.
	draft.Slug, draft.Status, draft.Fee, draft.CreatedAt = "draft-"+strings.ToLower(rand.Text()), Draft, -1, time.Now().UnixMilli()
	if err := m.shops.Insert(ctx, draft); err != nil {
		if old, found := m.Shop(ctx, draft.ID); found == nil { // two clicks at the same time
			return old, nil
		}
		return draft, err
	}
	return m.Refresh(ctx, draft.ID)
}

// maxShops [Private]: the biggest Config.Shops.
const maxShops = 50

// OwnerOf [Public]: the user ID of the seller of a shop; "ann" for "ann" and "ann~2".
func OwnerOf(shopID string) string {
	user, _, _ := strings.Cut(shopID, "~")
	return user
}

// Of [Public]: the shops of a user, the oldest first.
func (m *Module) Of(ctx context.Context, userID string) ([]Shop, error) {
	ids := []any{userID}
	for n := 2; n <= maxShops; n++ {
		ids = append(ids, fmt.Sprintf("%s~%d", userID, n))
	}
	found, err := m.Shops(ctx, "WHERE id IN (?"+strings.Repeat(", ?", len(ids)-1)+")", ids...)
	slices.SortFunc(found, func(a, b Shop) int { return slices.Index(ids, any(a.ID)) - slices.Index(ids, any(b.ID)) })
	return found, err
}

// AddShop [Public]: makes one more Draft for a user; it starts with the KHQR of the first shop.
func (m *Module) AddShop(ctx context.Context, userID, name string) (Shop, error) {
	old, err := m.Of(ctx, userID)
	if err != nil {
		return Shop{}, err
	}
	if len(old) == 0 {
		return m.start(ctx, Shop{ID: userID, Name: name})
	}
	if slices.ContainsFunc(old, func(s Shop) bool { return s.Status == Blocked }) {
		return Shop{}, Refuse("one of your shops is blocked, ask us first")
	}
	if len(old) >= m.config.Shops {
		return Shop{}, Refuse(fmt.Sprintf("you can have %d shops at most", m.config.Shops))
	}
	n := 2
	for slices.ContainsFunc(old, func(s Shop) bool { return s.ID == fmt.Sprintf("%s~%d", userID, n) }) {
		n++
	}
	return m.start(ctx, Shop{ID: fmt.Sprintf("%s~%d", userID, n), Name: name, Account: old[0].Account, PayName: old[0].PayName, Payout: old[0].Payout})
}

// Current [Public]: the ID of the shop that the signed-in user works on: ?shop=, then the cookie, then the first shop; never the shop of somebody else.
func (m *Module) Current(c *gin.Context) string {
	user, _ := m.config.Auth.CurrentUser(c)
	cookie, _ := c.Cookie(shopCookie)
	for _, id := range []string{c.Query("shop"), cookie} {
		if user.ID == "" || id == "" || OwnerOf(id) != user.ID {
			continue
		}
		if id == user.ID {
			return id
		}
		if found, err := m.shops.Find(c.Request.Context(), "WHERE id = ?", id); err != nil || len(found) > 0 {
			return id
		}
	}
	return user.ID
}

// apply [Private]: a Draft with all details waits for the Admin and gets its address.
func (m *Module) apply(ctx context.Context, in Shop) error {
	found, err := m.shops.Find(ctx, "WHERE id = ? AND status = ?", in.ID, Draft)
	if err != nil || len(found) == 0 {
		return err
	}
	slug, err := m.slug(ctx, in.Name)
	if err != nil {
		return err
	}
	status := Waiting
	if m.config.Open {
		status = Open
	}
	_, err = m.shops.Exec(ctx, "UPDATE {t} SET slug = ?, status = ?, created_at = ? WHERE id = ? AND status = ?", slug, status, time.Now().UnixMilli(), in.ID, Draft)
	return err
}

// slug [Private]: makes a free address from the name, it stays after a new name.
func (m *Module) slug(ctx context.Context, name string) (string, error) {
	base := strings.Trim(spaces.ReplaceAllString(strings.Map(unicode.ToLower, name), "-"), "-")
	if base == "" {
		base = "shop"
	}
	for i := 1; ; i++ {
		slug := base
		if i > 1 {
			slug = fmt.Sprintf("%s-%d", base, i)
		}
		if used, err := m.shops.Find(ctx, "WHERE slug = ? OR id = ?", slug, slug); err != nil || len(used) == 0 {
			return slug, err
		}
	}
}

// Set [Public]: changes what only you decide: Waiting, Open or Blocked with a reason, and the own fee, -1 = the normal one.
func (m *Module) Set(ctx context.Context, id, status, reason string, fee int64) (Shop, error) {
	if !slices.Contains([]string{Waiting, Open, Blocked}, status) || fee < -1 || fee > 10_000 || len([]rune(reason)) > 500 {
		return Shop{}, Refuse("wrong status, fee or reason")
	}
	if _, err := m.shops.Exec(ctx, "UPDATE {t} SET status = ?, reason = ?, fee = ? WHERE id = ?", status, reason, fee, id); err != nil {
		return Shop{}, err
	}
	return m.Refresh(ctx, id)
}

// Delete [Public]: deletes the shop of a user, with the last one the saved KHQR too; the lines of its money stay for your books.
func (m *Module) Delete(ctx context.Context, id string) error {
	if _, err := m.shops.Exec(ctx, "DELETE FROM {t} WHERE id = ?", id); err != nil {
		return err
	}
	if left, err := m.Of(ctx, OwnerOf(id)); err != nil || len(left) > 0 {
		return err
	}
	_, err := m.pays.Exec(ctx, "DELETE FROM {t} WHERE user_id = ?", OwnerOf(id))
	return err
}

// Shop [Public]: returns a shop by its ID or slug.
func (m *Module) Shop(ctx context.Context, key string) (Shop, error) {
	found, err := m.Shops(ctx, "WHERE id = ? OR slug = ?", key, key)
	if err == nil && len(found) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return Shop{}, err
	}
	return found[0], nil
}

// Shops [Public]: returns shops with their balance; sellers.Shops(ctx, "WHERE status = ? ORDER BY created_at DESC LIMIT 50", "open").
func (m *Module) Shops(ctx context.Context, where string, args ...any) ([]Shop, error) {
	found, err := m.shops.Find(ctx, where, args...)
	if err != nil || len(found) == 0 {
		return found, err
	}
	place, ids := map[string]int{}, make([]any, len(found))
	for i, s := range found {
		place[s.ID], ids[i], found[i].User, found[i].MapURL = i, s.ID, OwnerOf(s.ID), mapURL(s)
	}
	args = append([]any{time.Now().UnixMilli()}, ids...)
	rows, err := m.config.DB.QueryContext(ctx, m.sql("SELECT shop_id, SUM(cents), SUM(CASE WHEN hold > ? THEN 0 ELSE cents END) FROM {p}money WHERE shop_id IN (?"+strings.Repeat(", ?", len(ids)-1)+") GROUP BY shop_id"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sure := make([]int64, len(found)) // the balance without fees on hold
	for rows.Next() {
		var id string
		var cents, now int64
		if err := rows.Scan(&id, &cents, &now); err != nil {
			return nil, err
		}
		found[place[id]].Balance, sure[place[id]] = cents, now
	}
	for i := range found {
		found[i].Sells = found[i].Status == Open && (sure[i] > -m.config.Credit || m.fee(found[i]) == 0)
	}
	return found, rows.Err()
}

// sql [Private]: sets the table prefix and the placeholders of the database.
func (m *Module) sql(query string) string {
	return dbtable.SQL(m.config.Dialect, strings.ReplaceAll(query, "{p}", m.config.TablePrefix))
}

// fee [Private]: the fee of a shop, 300 = 3 %.
func (m *Module) fee(s Shop) int64 {
	if s.Fee >= 0 {
		return s.Fee
	}
	return m.config.Fee
}

// FeeOf [Public]: your fee for goods of a shop, in cents.
func (m *Module) FeeOf(s Shop, goodsCents int64) int64 { return (goodsCents*m.fee(s) + 5000) / 10_000 }

// Online [Public]: reports whether buyers can pay this shop online.
func (m *Module) Online(s Shop) bool {
	return s.Account != "" || m.config.Payout && s.Payout != ""
}

// Refresh [Public]: reads a shop and calls OnChange, so its products are shown or hidden; use it after Charge and Back.
func (m *Module) Refresh(ctx context.Context, id string) (Shop, error) {
	shop, err := m.Shop(ctx, id)
	if err == nil && m.config.OnChange != nil {
		err = m.config.OnChange(context.WithoutCancel(ctx), shop)
	}
	return shop, err
}

// Charge [Public]: takes the fee of an order from the balance, once for each order, and ends its hold; no shop, no fee.
func (m *Module) Charge(ctx context.Context, tx *sql.Tx, shopID, orderID string, goodsCents int64) error {
	if err := m.charge(ctx, tx, shopID, orderID, goodsCents, 0); err != nil {
		return err
	}
	return m.unhold(ctx, tx, orderID)
}

// ChargeLater [Public]: Charge for an order that can be fake: the fee hides products only after this time, or with Charge.
func (m *Module) ChargeLater(ctx context.Context, tx *sql.Tx, shopID, orderID string, goodsCents int64, after time.Duration) error {
	return m.charge(ctx, tx, shopID, orderID, goodsCents, time.Now().Add(after).UnixMilli())
}

// unhold [Private]: from now on the lines of an order count.
func (m *Module) unhold(ctx context.Context, tx *sql.Tx, orderID string) error {
	_, err := m.money.In(tx).Exec(ctx, "UPDATE {t} SET hold = 0 WHERE ref = ? AND hold > 0", orderID)
	return err
}

// EndHolds [Public]: hides the shops whose fees are old enough now; run it every few minutes.
func (m *Module) EndHolds(ctx context.Context) error {
	now := time.Now().UnixMilli()
	old, err := m.money.Find(ctx, "WHERE hold > 0 AND hold <= ?", now)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, e := range old {
		if seen[e.ShopID] {
			continue
		}
		seen[e.ShopID] = true
		if _, err := m.Refresh(ctx, e.ShopID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	// Last, so an error above is tried again.
	_, err = m.money.Exec(ctx, "UPDATE {t} SET hold = 0 WHERE hold > 0 AND hold <= ?", now)
	return err
}

// charge [Private]: saves the fee line of an order.
func (m *Module) charge(ctx context.Context, tx *sql.Tx, shopID, orderID string, goodsCents, hold int64) error {
	found, err := m.shops.In(tx).Find(ctx, "WHERE id = ?", shopID)
	if err != nil || len(found) == 0 {
		return err
	}
	fee := m.fee(found[0])
	return m.Add(ctx, tx, Entry{ID: "fee:" + orderID, ShopID: shopID, Kind: "fee", Ref: orderID, Cents: -m.FeeOf(found[0], goodsCents), Note: fmt.Sprintf("%d.%02d %%", fee/100, fee%100), Hold: hold})
}

// Back [Public]: gives everything back that an order has changed, once for each order.
func (m *Module) Back(ctx context.Context, tx *sql.Tx, shopID, orderID string) error {
	old, err := m.money.In(tx).Find(ctx, "WHERE ref = ? AND shop_id = ?", orderID, shopID)
	if err != nil {
		return err
	}
	cents := int64(0)
	for _, e := range old {
		cents -= e.Cents
	}
	if err := m.Add(ctx, tx, Entry{ID: "back:" + orderID, ShopID: shopID, Kind: "back", Ref: orderID, Cents: cents}); err != nil {
		return err
	}
	return m.unhold(ctx, tx, orderID)
}

// Add [Public]: saves money of a shop; the same ID is saved once, 0 cents never; tx or nil.
func (m *Module) Add(ctx context.Context, tx *sql.Tx, e Entry) error {
	if e.ID == "" || e.ShopID == "" || e.Kind == "" {
		return errors.New("seller-api: ID, ShopID and Kind are required")
	}
	if e.Cents == 0 {
		return nil
	}
	if tx == nil {
		return dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error { return m.Add(ctx, tx, e) })
	}
	table := m.money.In(tx)
	if old, err := table.Find(ctx, "WHERE id = ?", e.ID); err != nil || len(old) > 0 {
		return err
	}
	e.CreatedAt = time.Now().UnixMilli()
	return table.Insert(ctx, e)
}

// Money [Public]: returns 50 lines of a shop, newest first.
func (m *Module) Money(ctx context.Context, shopID string, page int) ([]Entry, error) {
	return m.money.Find(ctx, "WHERE shop_id = ? ORDER BY created_at DESC, id LIMIT 50 OFFSET ?", shopID, (min(max(page, 1), 1_000_000)-1)*50)
}

// Income [Public]: returns your fees since a time, without the ones you gave back.
func (m *Module) Income(ctx context.Context, since time.Time) (int64, error) {
	var cents int64
	err := m.config.DB.QueryRowContext(ctx, m.sql("SELECT COALESCE(-SUM(cents), 0) FROM {p}money WHERE created_at >= ? AND kind IN ('fee', 'coupon', 'back')"), since.UnixMilli()).Scan(&cents)
	return cents, err
}
