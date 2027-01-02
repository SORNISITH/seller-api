package sellerapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// Account [Public]: a saved KHQR of a seller, for all shops of this person.
type Account struct {
	ID        string `json:"id" db:"id,key,size=64"`
	UserID    string `json:"-" db:"user_id,size=191,index"`
	Account   string `json:"account" db:"account,size=600"` // "ann_shop@aclb", or the text of a KHQR
	PayName   string `json:"pay_name" db:"pay_name,size=25"`
	CreatedAt int64  `json:"created_at" db:"created_at"` // milliseconds
	Now       bool   `json:"now" db:"-"`                 // the shop of the request uses it
	Used      bool   `json:"used" db:"-"`                // one of the shops uses it
}

// accountOf [Private]: the KHQR of a shop.
func accountOf(s Shop) Account {
	user := OwnerOf(s.ID)
	sum := sha256.Sum256([]byte(user + "\x00" + s.Account))
	return Account{ID: hex.EncodeToString(sum[:16]), UserID: user, Account: s.Account, PayName: s.PayName, CreatedAt: time.Now().UnixMilli()}
}

// keep [Private]: saves the KHQR of a shop before and after a change, so the seller can go back.
func (m *Module) keep(ctx context.Context, in Shop) error {
	old, err := m.shops.Find(ctx, "WHERE id = ?", in.ID)
	if err != nil {
		return err
	}
	for _, s := range append(old, in) {
		if s.Account == "" {
			continue
		}
		a := accountOf(s)
		saved, err := m.pays.Find(ctx, "WHERE id = ?", a.ID)
		if err != nil {
			return err
		}
		if len(saved) > 0 {
			_, err = m.pays.Exec(ctx, "UPDATE {t} SET pay_name = ? WHERE id = ?", a.PayName, a.ID)
		} else if err = m.pays.Insert(ctx, a); err != nil {
			if again, found := m.pays.Find(ctx, "WHERE id = ?", a.ID); found == nil && len(again) > 0 { // two clicks at the same time
				err = nil
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Accounts [Public]: the KHQR that a seller used or uses, for the shop with this ID; the newest first.
func (m *Module) Accounts(ctx context.Context, shopID string) ([]Account, error) {
	user := OwnerOf(shopID)
	list, err := m.pays.Find(ctx, "WHERE user_id = ? ORDER BY created_at DESC, id LIMIT 50", user)
	if err != nil {
		return nil, err
	}
	shops, err := m.Of(ctx, user)
	for _, s := range shops {
		if s.Account == "" {
			continue
		}
		a := accountOf(s)
		i := slices.IndexFunc(list, func(one Account) bool { return one.ID == a.ID })
		if i < 0 { // a shop from before the list
			list, i = append(list, a), len(list)
		}
		list[i].Used, list[i].Now = true, list[i].Now || s.ID == shopID
	}
	return list, err
}

// UseAccount [Public]: a shop gets its money on another KHQR from now on, a saved one by ID or a new one; the old one stays in Accounts.
func (m *Module) UseAccount(ctx context.Context, shopID string, to Account) (Shop, error) {
	s, err := m.Shop(ctx, shopID)
	if err != nil {
		return s, err
	}
	if to.ID != "" {
		list, err := m.Accounts(ctx, shopID)
		if err != nil {
			return s, err
		}
		i := slices.IndexFunc(list, func(one Account) bool { return one.ID == to.ID })
		if i < 0 {
			return s, &Error{http.StatusNotFound, "this KHQR is not saved"}
		}
		to = list[i]
	}
	s.Account, s.PayName = strings.TrimSpace(to.Account), strings.TrimSpace(to.PayName)
	if s.Account == "" || len(s.Account) > 600 || len([]rune(s.PayName)) > 25 || strings.ContainsRune(s.Account+s.PayName, 0) {
		return s, Refuse("account is required")
	}
	if s.Status != Draft { // a Draft is checked when it is complete
		if err := m.check(ctx, &s); err != nil {
			return s, err
		}
	}
	if err := m.keep(ctx, s); err != nil {
		return s, err
	}
	if _, err := m.shops.Exec(ctx, "UPDATE {t} SET account = ?, pay_name = ? WHERE id = ?", s.Account, s.PayName, s.ID); err != nil {
		return s, err
	}
	return m.Refresh(ctx, s.ID)
}

// DeleteAccount [Public]: forgets a saved KHQR that no shop of the person uses.
func (m *Module) DeleteAccount(ctx context.Context, shopID, id string) error {
	list, err := m.Accounts(ctx, shopID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(list, func(a Account) bool { return a.ID == id && a.Used }) {
		return Refuse("a shop uses this KHQR, choose another one first")
	}
	_, err = m.pays.Exec(ctx, "DELETE FROM {t} WHERE id = ? AND user_id = ?", id, OwnerOf(shopID))
	return err
}

// isMap [Private]: tells if this is a link of Google Maps, or none.
func isMap(link string) bool {
	if link == "" {
		return true
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	switch host := strings.TrimPrefix(u.Host, "www."); host {
	case "maps.app.goo.gl", "maps.google.com":
		return true
	case "google.com", "goo.gl", "google.com.kh":
		return strings.HasPrefix(u.Path, "/maps")
	}
	return false
}

// mapURL [Private]: where a shop is on Google Maps: its own link, or a search for its address.
func mapURL(s Shop) string {
	if s.MapLink != "" {
		return s.MapLink
	}
	if strings.Trim(s.Address, "- ") == "" {
		return ""
	}
	return "https://www.google.com/maps/search/?api=1&query=" + url.QueryEscape(strings.TrimSuffix(s.Address+", "+s.Province, ", "))
}

// handleAccounts [Route]: GET /api/sellers/me/accounts
func (m *Module) handleAccounts(c *gin.Context) {
	list, err := m.Accounts(c.Request.Context(), m.Current(c))
	if list == nil {
		list = []Account{}
	}
	m.answer(c, list, err)
}

// handleUse [Route]: PUT /api/sellers/me/account {"id": "..."} or {"account": "ann_shop@aclb", "pay_name": "Ann Shop"}
func (m *Module) handleUse(c *gin.Context) {
	var in struct {
		ID, Account string
		PayName     string `json:"pay_name"`
	}
	if read(c, &in) {
		s, err := m.UseAccount(c.Request.Context(), m.Current(c), Account{ID: in.ID, Account: in.Account, PayName: in.PayName})
		s.Fee = m.fee(s)
		m.answer(c, s, err)
	}
}

// handleForget [Route]: DELETE /api/sellers/me/accounts/:id
func (m *Module) handleForget(c *gin.Context) {
	m.answer(c, gin.H{"ok": true}, m.DeleteAccount(c.Request.Context(), m.Current(c), c.Param("id")))
}
