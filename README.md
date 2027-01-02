# seller-api: Shops of sellers with a balance and your fee

**[Example](https://sornisith.github.io/example/seller-api)**

Many shops sell on your site, and buyers pay to the shop, not to you. Each shop has a balance at you: every order takes your fee from it, and its products are hidden while it is empty. You open, block and look at the shops.

## Configuration

```go
sellers := sellerapi.New(sellerapi.Config{
	Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect),
	Fee: 300, Credit: 500, // 3 %, a shop sells until its balance is -5.00
	Admin:    perms.Require("sellers", "manage"),
	OnChange: func(ctx context.Context, s sellerapi.Shop) error { return showProducts(ctx, s.ID, s.Sells) },
	UI:       sellerui.New(sellerui.Config{Provinces: sellerui.Cambodia}),
})
err := sellers.Init()

err = sellers.Charge(ctx, tx, order.SellerID, order.ID, order.SubtotalCents) // the order is accepted or paid
err = sellers.Back(ctx, tx, order.SellerID, order.ID)                        // the order is cancelled or returned
shop, err := sellers.Refresh(ctx, order.SellerID)                            // after the transaction, calls OnChange
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `DB` | `*sql.DB` | required |
| `Router` | `gin.IRouter` | none = no routes |
| `Auth` | `authapi.Authenticator` | required with `Router` |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `Fee` | `int64` | `0`; `300` = 3 % of the goods |
| `Credit` | `int64` | `0`; `500`: sells until the balance is -5.00 |
| `Currency` | `string` | `"USD"`, in cents; `"KHR"` in riel |
| `Payout` | `bool` | `false`; `true` = a shop can give an ABA account, and the bank splits each payment |
| `Open` | `bool` | `false` = the `Admin` opens a new shop |
| `Check` | `func(ctx, *Shop) error` | none; checks the bank account, an error of `Refuse` is shown |
| `Drafts` | `bool` | `false`; `true` = a seller adds products first and applies later |
| `Shops` | `int` | `1`; `5` = a person can have 5 shops, 50 at most, needs `Drafts` |
| `OnOpen` | `func(ctx, Shop) error` | none; before the `Admin` opens a shop, an error of `Refuse` stops it |
| `TopUp` | `func(ctx, Shop, cents int64) (url string, error)` | none = only the `Admin` adds money |
| `OnChange` | `func(ctx, Shop) error` | none; shows or hides the products, see `shop.Sells` |
| `Count` | `func(ctx, shops []Shop) error` | none; fills `Orders`, `Cancelled`, `Got`, `Verified` and `Own` for the list of the `Admin` |
| `Admin` | `gin.HandlerFunc` | none = no admin routes |
| `UI` | `sellerapi.Frontend` | none; `sellerui.New(sellerui.Config{})` |
| `Prefix` | `string` | `"/api/sellers"` |
| `TablePrefix` | `string` | `"nz_seller_"` |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

Add money with KHQR to your own account, with `khqr-api`:

```go
sellerapi.Config{TopUp: func(ctx context.Context, s sellerapi.Shop, cents int64) (string, error) {
	return khqr.Pay(ctx, khqrapi.Order{Ref: "topup:" + s.ID + ":" + rand.Text(), Title: "Balance of " + s.Name, Amount: cents, Back: "/sell"})
}}

// khqrapi.Config{OnPaid}
err = sellers.Add(ctx, nil, sellerapi.Entry{ID: "topup:" + p.ID, ShopID: shopID, Kind: "topup", Cents: p.Amount})
```

Check the account of the seller:

```go
sellerapi.Config{Check: func(_ context.Context, s *sellerapi.Shop) error {
	if s.Account != "" && khqrapi.Check(s.Account, s.PayName, "") != nil {
		return sellerapi.Refuse("this Bakong account is not right")
	}
	return nil
}}
```

The bank splits the payment, with PayWay of `pay-api`:

```go
kept := min(o.TotalCents, sellers.FeeOf(shop, o.SubtotalCents)) // your part, the shop gets the rest
url, err := payway.Checkout(ctx, payapi.Checkout{Product: payapi.Product{Price: "100.00 USD"}, Shares: []payapi.Share{{Account: shop.Payout, Price: "97.00 USD"}}})

// after the payment: Charge takes the fee, this line gives it back because you have it already
err = sellers.Add(ctx, nil, sellerapi.Entry{ID: "split:" + o.ID, ShopID: shop.ID, Kind: "split", Cents: kept})
```

## API

- `sellerapi.New(config Config) *Module`, `(m *Module) Init() error`
- `Save(ctx, Shop) (Shop, error)`, `Shop(ctx, idOrSlug) (Shop, error)`, `Shops(ctx, where, args...) ([]Shop, error)`, `Delete(ctx, id) error`
- `Accounts(ctx, shopID) ([]Account, error)`, `UseAccount(ctx, shopID, Account{ID: id}) (Shop, error)`, `DeleteAccount(ctx, shopID, id) error`: every KHQR of a seller stays saved, each shop can go back to one
- `Of(ctx, userID) ([]Shop, error)`: all shops of a person; `AddShop(ctx, userID, name) (Shop, error)`: one more, it starts with the KHQR of the first
- `sellerapi.OwnerOf(shopID) string`: user ID of the seller; `Current(c) string`: the shop that the signed-in user works on
- `Set(ctx, id, status, reason, fee) (Shop, error)`: `Waiting`, `Open`, `Blocked`; fee `-1` = the normal one
- `Charge(ctx, tx, shopID, orderID, goodsCents) error`, `Back(ctx, tx, shopID, orderID) error`: once for each order
- `ChargeLater(ctx, tx, shopID, orderID, goodsCents, after) error`: for an order that can be fake, products stay until `after` or `Charge`; `EndHolds(ctx) error` in a job every few minutes
- `Add(ctx, tx, Entry) error`: other money, the same `ID` is saved once; `Money(ctx, shopID, page) ([]Entry, error)`
- `FeeOf(shop, goodsCents) int64`, `Online(shop) bool`
- `Refresh(ctx, id) (Shop, error)`, `Income(ctx, since) (cents int64, error)`
- `sellerapi.Refuse(message) error`, `sellerapi.ErrNotFound`

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/sellers/shops/:id` | open shop by ID or slug: name, phone, address, `map_url`, payments, delivery prices |
| `GET` `PUT` | `/api/sellers/me` | own shop; `404` without one |
| `POST` | `/api/sellers/me/start` `{"name": "Ann"}` | with `Drafts`: a new shop with `"status": "draft"`; `PUT` with all details makes it `"waiting"` |
| `GET` | `/api/sellers/me/shops` | `{"shops": [], "now": "USER~2", "most": 5}` |
| `POST` | `/api/sellers/me/shops` `{"name": "Ann Books"}` | with `Drafts`: one more shop |
| `PUT` | `/api/sellers/me/shop` `{"id": "USER~2"}` | the shop for the next requests, in a cookie |
| `PUT` | `/api/sellers/me/pictures` `{"image": "/a.png"}` or `{"cover": "/c.png"}` | own shop; changes only the picture |
| `GET` | `/api/sellers/me/accounts` | `[{"id": "", "account": "ann_shop@aclb", "pay_name": "", "now": true, "used": true}]`, saved KHQR |
| `PUT` | `/api/sellers/me/account` `{"id": ""}` or `{"account": "", "pay_name": ""}` | own shop with this KHQR; changes nothing else |
| `DELETE` | `/api/sellers/me/accounts/:id` | `400` while a shop uses it |
| `GET` | `/api/sellers/me/money?page=1` | own money lines |
| `POST` | `/api/sellers/me/topup` `{"cents": 1000}` | `{"url": "payment page"}` |

All `/me` routes take `?shop=USER~2`, else the shop of the cookie, else the first one.

For the `Admin`:

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/sellers/admin?status=waiting&q=&page=1` | `{"shops": [], "income": 0}`, income of this month; `q`: name, phone, bank account, address of the page or ID |
| `PUT` | `/api/sellers/admin/:id` `{"status": "open", "reason": "", "fee": -1}` | shop; without `fee` it stays |
| `GET` `POST` | `/api/sellers/admin/:id/money` `{"cents": 1000, "note": "cash"}` | money lines / shop |

## Limits

- The module never touches the money of buyers.
- `Back` does not take a `split` line back: the shop pays the whole price back to the buyer, so your part belongs to the shop.
- A shop that hides an order from you pays no fee: ask the buyers and show it with `Count`.
- The first shop has the ID of the user, the next ones `USER~2`, `USER~3`: use `OwnerOf` for messages and rights.
- `Delete` keeps the money lines.
