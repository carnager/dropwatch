package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dropwatch/internal/karma"
	"dropwatch/internal/model"
)

func karmaClient(c model.KarmaConfig) *karma.Client {
	return karma.New(c.ServerURL(), c.Token)
}

// RunKarmaWisher adds due release notifications to Karma's wishlist every
// minute while automatic wishlisting is enabled.
func (s *Server) RunKarmaWisher(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := s.wishPending(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("karma: %v", err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func (s *Server) wishPending(ctx context.Context, now time.Time) error {
	cfg := s.config().Karma
	if !cfg.Enabled || !cfg.AutoWish {
		return nil
	}
	pending, err := s.store.PendingWishes(now, cfg.Since)
	if err != nil || len(pending) == 0 {
		return err
	}
	var want []model.ReleaseNotification
	var skipped []int64
	for _, n := range pending {
		if cfg.Wants(n) {
			want = append(want, n)
		} else {
			skipped = append(skipped, n.ID)
		}
	}
	if err := s.store.MarkWished(skipped, now); err != nil {
		return err
	}
	client := karmaClient(cfg)
	for _, n := range want {
		query := karma.BuildQuery(n.ArtistName, n.Title)
		if query == "" {
			if err := s.store.MarkWished([]int64{n.ID}, now); err != nil {
				return err
			}
			continue
		}
		_, err := client.AddWish(ctx, query, cfg.Lossless)
		if err != nil && !errors.Is(err, karma.ErrAlreadyWished) {
			return err // not marked: retried next minute
		}
		if err == nil {
			log.Printf("karma: added %q to wishlist", query)
		}
		if err := s.store.MarkWished([]int64{n.ID}, now); err != nil {
			return err
		}
	}
	return nil
}

// handleKarmaTest checks Karma connectivity using the settings form as it is
// now (unsaved edits included, stored token filling the gap).
func (s *Server) handleKarmaTest(w http.ResponseWriter, r *http.Request) {
	var update model.ConfigUpdate
	if !decodeOne(w, r, 16<<10, &update) {
		return
	}
	cfg := update.Apply(s.config()).Karma
	if u, err := url.Parse(cfg.ServerURL()); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeErr(w, http.StatusBadRequest, "enter a Karma server URL first")
		return
	}
	if cfg.Token == "" {
		writeErr(w, http.StatusBadRequest, "enter a Karma token first")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	st, err := karmaClient(cfg).Status(ctx)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"version":    st.Version,
		"username":   st.Username,
		"connection": st.Connection.State,
	})
}

func (s *Server) handleKarmaWishes(w http.ResponseWriter, r *http.Request) {
	cfg := s.config().Karma
	if !cfg.Enabled {
		writeErr(w, http.StatusBadRequest, "Karma is not enabled")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	wishes, err := karmaClient(cfg).Wishes(ctx)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if wishes == nil {
		wishes = []karma.Wish{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"wishes": wishes,
		"webUrl": cfg.LinkURL(),
	})
}

type karmaQueryRequest struct {
	Artist   string `json:"artist"`
	Title    string `json:"title"`
	Query    string `json:"query"`
	Lossless *bool  `json:"lossless"`
}

func (q karmaQueryRequest) buildQuery() string {
	if strings.TrimSpace(q.Query) != "" {
		return karma.BuildQuery(q.Query, "")
	}
	return karma.BuildQuery(q.Artist, q.Title)
}

func (s *Server) handleKarmaSearch(w http.ResponseWriter, r *http.Request) {
	cfg := s.config().Karma
	if !cfg.Enabled {
		writeErr(w, http.StatusBadRequest, "Karma is not enabled")
		return
	}
	var req karmaQueryRequest
	if !decodeOne(w, r, 4096, &req) {
		return
	}
	query := req.buildQuery()
	if query == "" {
		writeErr(w, http.StatusBadRequest, "missing search query")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	res, err := karmaClient(cfg).Search(ctx, query)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"search": res,
		"url":    fmt.Sprintf("%s/#/search/%d", cfg.LinkURL(), res.ID),
	})
}

func (s *Server) handleKarmaWish(w http.ResponseWriter, r *http.Request) {
	cfg := s.config().Karma
	if !cfg.Enabled {
		writeErr(w, http.StatusBadRequest, "Karma is not enabled")
		return
	}
	var req karmaQueryRequest
	if !decodeOne(w, r, 4096, &req) {
		return
	}
	query := req.buildQuery()
	if query == "" {
		writeErr(w, http.StatusBadRequest, "missing wishlist query")
		return
	}
	lossless := cfg.Lossless
	if req.Lossless != nil {
		lossless = *req.Lossless
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	client := karmaClient(cfg)
	wish, err := client.AddWish(ctx, query, lossless)
	if errors.Is(err, karma.ErrAlreadyWished) {
		link := cfg.LinkURL() + "/#/wishlist"
		found := karma.Wish{Query: query, Lossless: lossless}
		if existing, listErr := client.Wishes(ctx); listErr == nil {
			for _, w := range existing {
				if strings.EqualFold(w.Query, query) {
					found = w
					link = cfg.LinkURL() + "/#/wishlist/" + strconv.FormatInt(w.ID, 10)
					break
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"wish":          found,
			"url":           link,
			"alreadyExists": true,
		})
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"wish":          wish,
		"url":           cfg.LinkURL() + "/#/wishlist/" + strconv.FormatInt(wish.ID, 10),
		"alreadyExists": false,
	})
}
