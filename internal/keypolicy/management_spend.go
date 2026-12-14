package keypolicy

// Phi's fork: management routes for weekly spend limits. CPAMP pushes its
// price book here and reads and resets the keys' windows.

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	log "github.com/sirupsen/logrus"
)

type priceBookView struct {
	Version    string     `json:"version"`
	Models     int        `json:"models"`
	ReceivedAt *time.Time `json:"received_at"`
}

type spendWindowView struct {
	WindowID  keyspend.WindowID `json:"window_id"`
	StartedAt time.Time         `json:"started_at"`
	ResetsAt  time.Time         `json:"resets_at"`
	SpentUSD  float64           `json:"spent_usd"`
	// UnpricedModels are the models this window charged at the book's highest rates.
	UnpricedModels []string `json:"unpriced_models"`
}

type keyUsageView struct {
	WeeklyLimitUSD *float64         `json:"weekly_limit_usd"`
	Weekly         *spendWindowView `json:"weekly"`
}

type resetUsageRequest struct {
	ExpectedWindowID *keyspend.WindowID `json:"expected_window_id"`
}

func (a *ManagementAPI) meterOrUnavailable(c *gin.Context) bool {
	if a.Meter == nil {
		writeError(c, http.StatusServiceUnavailable, "key_spend_unavailable", "the key usage file could not be opened; see CPA's log")
		return false
	}
	return true
}

func priceView(book *keyspend.PriceBook) priceBookView {
	if book == nil {
		return priceBookView{}
	}
	at := book.ReceivedAt()
	return priceBookView{Version: book.Version(), Models: book.Models(), ReceivedAt: &at}
}

// getPrices answers the stored book's version, so CPAMP pushes only when its own differs.
func (a *ManagementAPI) getPrices(c *gin.Context) {
	if !a.meterOrUnavailable(c) {
		return
	}
	c.JSON(http.StatusOK, priceView(a.Meter.Prices()))
}

// putPrices stores CPAMP's whole price book; a book with the stored version is a no-op.
func (a *ManagementAPI) putPrices(c *gin.Context) {
	if !a.meterOrUnavailable(c) {
		return
	}
	data, err := c.GetRawData()
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_body", "failed to read body")
		return
	}
	doc, err := keyspend.DecodePriceBook(data)
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_price_book", err.Error())
		return
	}
	if err = a.Meter.SetPrices(doc); err != nil {
		log.WithError(err).Error("key policy: price book not saved")
		writeError(c, http.StatusInternalServerError, "price_book_write_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, priceView(a.Meter.Prices()))
}

func windowView(w keyspend.Window) *spendWindowView {
	if w.ID == "" {
		return nil
	}
	return &spendWindowView{WindowID: w.ID, StartedAt: w.StartedAt.UTC(), ResetsAt: w.ResetsAt(keyspend.Weekly).UTC(), SpentUSD: w.Spent.USD(),
		UnpricedModels: append([]string{}, w.Unpriced...)}
}

// refuseLimitWithoutPrices answers 400 price_book_missing when limit, the
// weekly limit a key would get, is set while the meter can't count spend
// (keyspend.Meter.CanCount): every call of the key would get 503. kept is the
// limit an edit of an active key's or the default's existing policy keeps,
// which is allowed unchanged; nil for anything else. It reports whether it
// answered.
func (a *ManagementAPI) refuseLimitWithoutPrices(c *gin.Context, kept, limit *WeeklyLimit) bool {
	if limit == nil || a.Meter.CanCount() || (kept != nil && *kept == *limit) {
		return false
	}
	writeError(c, http.StatusBadRequest, "price_book_missing", "CPA has no price book yet, so it can't count a weekly limit; push prices first")
	return true
}

// keptLimit is the weekly limit stored for id when id is the default or an
// active key, the policies an edit may keep while there are no prices.
func (a *ManagementAPI) keptLimit(id PolicyID) *WeeklyLimit {
	doc, err := a.Store.Document()
	if err != nil {
		return nil
	}
	if id.IsDefault {
		if doc.Default == nil {
			return nil
		}
		return doc.Default.WeeklyLimit
	}
	entry, ok := doc.Keys[id.Hash]
	if !ok || !activeHashes(a.Keys.APIKeys())[id.Hash] {
		return nil
	}
	return entry.WeeklyLimit
}

// newKeyLimit is the weekly limit a key created with policy gets: its own, or
// the default's when it has none.
func (a *ManagementAPI) newKeyLimit(policy *Policy) *WeeklyLimit {
	if policy != nil {
		return policy.WeeklyLimit
	}
	if doc, err := a.Store.Document(); err == nil && doc.Default != nil {
		return doc.Default.WeeklyLimit
	}
	return nil
}

// usage lists every current client key with its weekly limit (its own or the
// default's) and its open window, and any other hash that still has a window.
func (a *ManagementAPI) usage(c *gin.Context) {
	if !a.meterOrUnavailable(c) {
		return
	}
	doc, err := a.Store.Document()
	if err != nil {
		a.writeStoreError(c, err)
		return
	}
	windows := a.Meter.Windows(time.Now())
	hashes := activeHashes(a.Keys.APIKeys())
	for hash := range windows {
		hashes[KeyHash(hash)] = true
	}
	out := make(map[KeyHash]keyUsageView, len(hashes))
	for hash := range hashes {
		var view keyUsageView
		if entry, ok := doc.Keys[hash]; ok && entry.WeeklyLimit != nil {
			view.WeeklyLimitUSD = &entry.WeeklyLimit.USD
		} else if !ok && doc.Default != nil && doc.Default.WeeklyLimit != nil {
			view.WeeklyLimitUSD = &doc.Default.WeeklyLimit.USD
		}
		view.Weekly = windowView(windows[string(hash)][keyspend.Weekly])
		out[hash] = view
	}
	c.JSON(http.StatusOK, gin.H{"keys": out})
}

// resetUsage closes the key's weekly window named by expected_window_id and
// answers 204 only after the cleared window and its receipt are saved. A retry
// naming the window it already reset answers 204 and keeps any newer window;
// another ID answers 409 spend_window_changed with the current window.
func (a *ManagementAPI) resetUsage(c *gin.Context) {
	id, ok := a.policyID(c, c.Param("id"))
	if !ok {
		return
	}
	if id.IsDefault {
		writeError(c, http.StatusBadRequest, "invalid_policy_id", "usage belongs to a key; use its hash")
		return
	}
	body, ok := decodeStrict[resetUsageRequest](c)
	if !ok {
		return
	}
	if body.ExpectedWindowID == nil || *body.ExpectedWindowID == "" {
		writeError(c, http.StatusBadRequest, "invalid_body", "expected_window_id is required")
		return
	}
	if !a.meterOrUnavailable(c) {
		return
	}
	err := a.Meter.Reset(string(id.Hash), keyspend.Weekly, *body.ExpectedWindowID)
	switch {
	case errors.Is(err, keyspend.ErrWindowChanged):
		current := windowView(a.Meter.Windows(time.Now())[string(id.Hash)][keyspend.Weekly])
		c.JSON(http.StatusConflict, gin.H{"error": "spend_window_changed", "message": err.Error(), "current": current})
	case err != nil:
		log.WithField("key_hash", id.Hash).WithError(err).Error("key policy: usage reset not saved")
		writeError(c, http.StatusInternalServerError, "usage_reset_failed", err.Error())
	default:
		c.Status(http.StatusNoContent)
	}
}
