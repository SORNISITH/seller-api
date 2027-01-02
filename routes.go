package sellerapi

import (
	"crypto/rand"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	"github.com/gin-gonic/gin"
)

// mount [Private]: adds the routes and pages.
func (m *Module) mount() error {
	c := m.config
	r := c.Router.Group(c.Prefix)
	r.GET("/shops/:id", m.handleShop)
	me := r.Group("/me", c.Auth.RequireAuth())
	me.GET("", m.handleMe)
	me.PUT("", m.handleSave)
	me.PUT("/pictures", m.handlePictures)
	me.GET("/accounts", m.handleAccounts)
	me.PUT("/account", m.handleUse)
	me.DELETE("/accounts/:id", m.handleForget)
	me.GET("/money", m.handleMoney)
	if c.Drafts {
		me.POST("/start", m.handleStart)
		me.POST("/shops", m.handleAddShop)
	}
	me.GET("/shops", m.handleShops)
	me.PUT("/shop", m.handleChoose)
	me.POST("/topup", m.handleTopUp)
	if c.Admin != nil {
		admin := r.Group("/admin", c.Auth.RequireAuth(), c.Admin)
		admin.GET("", m.handleAll)
		admin.PUT("/:id", m.handleSet)
		admin.GET("/:id/money", m.handleMoney)
		admin.POST("/:id/money", m.handleAdd)
	}
	if c.UI == nil {
		return nil
	}
	login := "/login"
	if auth, ok := c.Auth.(*authapi.Module); ok {
		login = auth.Routes.LoginPage
	}
	return c.UI.Mount(c.Router, r.BasePath(), login, c.Currency, c.Fee, c.Credit, c.TopUp != nil, c.Payout, c.Admin != nil)
}

// answer [Private]: writes the value, or the error.
func (m *Module) answer(c *gin.Context, value any, err error) {
	var refused *Error
	switch {
	case errors.As(err, &refused):
		c.JSON(refused.Status, gin.H{"error": refused.Message})
	case err != nil:
		m.config.Logger.Error("seller-api: "+c.Request.Method+" "+c.FullPath(), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
	default:
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, value)
	}
}

// read [Private]: reads a small JSON body, or answers 400.
func read(c *gin.Context, into any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<16)
	if err := c.ShouldBindJSON(into); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return false
	}
	return true
}

// handleShop [Route]: GET /api/sellers/shops/:id, what buyers can see
func (m *Module) handleShop(c *gin.Context) {
	s, err := m.Shop(c.Request.Context(), c.Param("id"))
	if err == nil && s.Status != Open {
		err = ErrNotFound
	}
	m.answer(c, gin.H{"id": s.ID, "slug": s.Slug, "name": s.Name, "about": s.About, "phone": s.Phone, "image": s.Image, "cover": s.Cover, "province": s.Province, "address": s.Address, "map_url": s.MapURL, "cash": !s.NoCash, "online": m.Online(s),
		"near_cents": s.NearCents, "far_cents": s.FarCents, "free_cents": s.FreeCents, "sells": s.Sells}, err)
}

// shopCookie [Private]: keeps the shop that a seller with many shops works on.
const shopCookie = "nz_shop"

// choose [Private]: remembers the shop for the next pages.
func choose(c *gin.Context, id string) {
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(shopCookie, id, 365*24*3600, "/", "", false, true)
}

// handleShops [Route]: GET /api/sellers/me/shops, the own shops, the current one and how many are allowed
func (m *Module) handleShops(c *gin.Context) {
	user, _ := m.config.Auth.CurrentUser(c)
	shops, err := m.Of(c.Request.Context(), user.ID)
	list := make([]gin.H, len(shops))
	for i, s := range shops {
		list[i] = gin.H{"id": s.ID, "slug": s.Slug, "name": s.Name, "image": s.Image, "status": s.Status}
	}
	m.answer(c, gin.H{"shops": list, "now": m.Current(c), "most": m.config.Shops}, err)
}

// handleAddShop [Route]: POST /api/sellers/me/shops {"name": "Ann Books"}, one more shop, it is the current one then
func (m *Module) handleAddShop(c *gin.Context) {
	var in struct{ Name string }
	if user, _ := m.config.Auth.CurrentUser(c); read(c, &in) {
		s, err := m.AddShop(c.Request.Context(), user.ID, in.Name)
		if err == nil {
			choose(c, s.ID)
		}
		s.Fee = m.fee(s)
		m.answer(c, s, err)
	}
}

// handleChoose [Route]: PUT /api/sellers/me/shop {"id": "USER~2"}, the shop for the next pages
func (m *Module) handleChoose(c *gin.Context) {
	var in struct{ ID string }
	if !read(c, &in) {
		return
	}
	user, _ := m.config.Auth.CurrentUser(c)
	s, err := m.Shop(c.Request.Context(), in.ID)
	if err == nil && s.User != user.ID {
		err = ErrNotFound
	}
	if err == nil {
		choose(c, s.ID)
	}
	m.answer(c, gin.H{"id": s.ID}, err)
}

// handleMe [Route]: GET /api/sellers/me?shop=USER~2, 404 without a shop
func (m *Module) handleMe(c *gin.Context) {
	s, err := m.Shop(c.Request.Context(), m.Current(c))
	s.Fee = m.fee(s)
	m.answer(c, s, err)
}

// handleSave [Route]: PUT /api/sellers/me
func (m *Module) handleSave(c *gin.Context) {
	var in Shop
	if read(c, &in) {
		in.ID = m.Current(c)
		s, err := m.Save(c.Request.Context(), in)
		s.Fee = m.fee(s)
		m.answer(c, s, err)
	}
}

// handlePictures [Route]: PUT /api/sellers/me/pictures {"image": "/api/files/1"} or {"cover": "/api/files/2"}, the rest stays
func (m *Module) handlePictures(c *gin.Context) {
	var in struct{ Image, Cover *string }
	if read(c, &in) {
		s, err := m.Pictures(c.Request.Context(), m.Current(c), in.Image, in.Cover)
		s.Fee = m.fee(s)
		m.answer(c, s, err)
	}
}

// handleStart [Route]: POST /api/sellers/me/start, a shop that buyers do not see yet
func (m *Module) handleStart(c *gin.Context) {
	var in struct{ Name string }
	if read(c, &in) {
		s, err := m.Start(c.Request.Context(), m.Current(c), in.Name)
		s.Fee = m.fee(s)
		m.answer(c, s, err)
	}
}

// handleMoney [Route]: GET /api/sellers/me/money?page=1 /api/sellers/admin/:id/money
func (m *Module) handleMoney(c *gin.Context) {
	id, page := c.Param("id"), 0
	if id == "" {
		id = m.Current(c)
	}
	page, _ = strconv.Atoi(c.Query("page"))
	list, err := m.Money(c.Request.Context(), id, page)
	m.answer(c, list, err)
}

// handleTopUp [Route]: POST /api/sellers/me/topup
func (m *Module) handleTopUp(c *gin.Context) {
	var in struct{ Cents int64 }
	if !read(c, &in) {
		return
	}
	s, err := m.Shop(c.Request.Context(), m.Current(c))
	page := ""
	switch {
	case err != nil:
	case m.config.TopUp == nil:
		err = Refuse("ask us how to pay")
	case in.Cents < 1 || in.Cents > 1_000_000_000:
		err = Refuse("wrong amount")
	default:
		page, err = m.config.TopUp(c.Request.Context(), s, in.Cents)
	}
	m.answer(c, gin.H{"url": page}, err)
}

// handleAll [Route]: GET /api/sellers/admin?status=waiting&q=ann&page=1
func (m *Module) handleAll(c *gin.Context) {
	ctx, page := c.Request.Context(), 0
	page, _ = strconv.Atoi(c.Query("page"))
	q := strings.TrimSpace(c.Query("q"))
	escape := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	like := "%" + escape.Replace(strings.ToLower(q)) + "%"
	shops, err := m.Shops(ctx, "WHERE (? = '' OR status = ?) AND (LOWER(name) LIKE ? ESCAPE '!' OR phone LIKE ? ESCAPE '!' OR LOWER(account) LIKE ? ESCAPE '!' OR slug = ? OR id = ? OR id LIKE ? ESCAPE '!') ORDER BY created_at DESC, id LIMIT 50 OFFSET ?", c.Query("status"), c.Query("status"), like, like, like, q, q, escape.Replace(q)+"~%", (min(max(page, 1), 1_000_000)-1)*50)
	if err != nil {
		m.answer(c, nil, err)
		return
	}
	if m.config.Count != nil && len(shops) > 0 {
		if err := m.config.Count(ctx, shops); err != nil {
			m.answer(c, nil, err)
			return
		}
	}
	now := time.Now()
	income, err := m.Income(ctx, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()))
	m.answer(c, gin.H{"shops": shops, "income": income}, err)
}

// handleSet [Route]: PUT /api/sellers/admin/:id
func (m *Module) handleSet(c *gin.Context) {
	var in struct {
		Status, Reason string
		Fee            *int64 // nil -> stays
	}
	if !read(c, &in) {
		return
	}
	ctx := c.Request.Context()
	s, err := m.Shop(ctx, c.Param("id"))
	if err == nil && in.Status == Open && s.Status != Open && m.config.OnOpen != nil {
		err = m.config.OnOpen(ctx, s)
	}
	if err == nil {
		fee := s.Fee
		if in.Fee != nil {
			fee = *in.Fee
		}
		s, err = m.Set(ctx, s.ID, in.Status, strings.TrimSpace(in.Reason), fee)
	}
	m.answer(c, s, err)
}

// handleAdd [Route]: POST /api/sellers/admin/:id/money, cash or a bank payment that you got
func (m *Module) handleAdd(c *gin.Context) {
	var in struct {
		Cents int64
		Note  string
	}
	if !read(c, &in) {
		return
	}
	ctx := c.Request.Context()
	s, err := m.Shop(ctx, c.Param("id"))
	if err == nil && (in.Cents == 0 || in.Cents > 1_000_000_000 || in.Cents < -1_000_000_000 || len([]rune(in.Note)) > 500) {
		err = Refuse("wrong amount or note")
	}
	if err == nil {
		err = m.Add(ctx, nil, Entry{ID: "change:" + rand.Text(), ShopID: s.ID, Kind: "change", Cents: in.Cents, Note: in.Note})
	}
	if err == nil {
		s, err = m.Refresh(ctx, s.ID)
	}
	m.answer(c, s, err)
}
