package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zachjustice/quality-flipping-algorithm/internal/auth"
	"github.com/zachjustice/quality-flipping-algorithm/internal/journal"
)

func ptr[T any](v T) *T { return &v }

func suggestion(item, price int64) journal.Suggestion {
	return journal.Suggestion{ItemID: item, Name: fmt.Sprintf("Item %d", item), BuyPrice: price, SellPrice: price + 20, Qty: 10,
		NetUnit: 17.6, EProfit: 176, PBuy: 1.0 / 3, PSell: 1, PBuyLCB: ptr(0.1), Q: 0.3, HorizonHours: 4, ExpectedHoldH: ptr(2.0)}
}

func servedRecord(key, hash string) journal.RecommendationRecord {
	return journal.RecommendationRecord{CreatedAtMs: 5_000, ScoreGeneratedAtMs: ptr(int64(4_999)), Source: journal.SourceRecommendation,
		GitSHA: "sha", Semantics: journal.SemanticsServedRecommendation, Config: map[string]any{"horizon_hours": 4.0},
		RequestKey: &key, RequestHash: &hash}
}

// portfolios writes the same ids into two Characters of each of two Accounts,
// with a price and a quantity of its own in each, and then reads every one of
// them back. A lost owner predicate shows as another's numbers.
func portfolios(ctx context.Context, path string) error {
	j, err := journal.Open(path)
	if err != nil {
		return err
	}
	defer j.Close()
	var owners []journal.PortfolioOwner
	for _, name := range []string{"alice-main", "alice-alt", "bob-main", "bob-alt"} {
		account, _, _ := strings.Cut(name, "-")
		owners = append(owners, journal.PortfolioOwner{UserID: auth.UserID(account), CharacterID: name})
	}
	recommendations := map[string]int64{}
	for i, owner := range owners {
		pf, err := j.PortfolioFor(ctx, owner)
		if err != nil {
			return err
		}
		price, filled := int64(100*(i+1)), int64(10+i)
		served, err := pf.RecordServedRecommendation(ctx, servedRecord("same-key", owner.CharacterID),
			[]journal.Suggestion{suggestion(554, price), suggestion(561, price)},
			func(int64) ([]byte, error) { return fmt.Appendf(nil, `{"price":%d}`, price), nil })
		if err != nil {
			return err
		}
		recommendations[owner.CharacterID] = served.RecommendationID
		if _, err := pf.MeterAdvice(ctx, journal.AdviceMeter{ServedAtMs: 5_000, Ideas: []int64{554}}); err != nil {
			return err
		}
		merged, err := pf.Offers().MergeImported(ctx, []journal.OfferRecord{
			{UUID: "same-buy", ItemID: 554, ItemName: "Fire rune", IsBuy: true, Price: price, QtyFilled: filled, QtyTotal: 20,
				Slot: ptr(int64(1)), State: "BUYING", PostedAtMs: ptr(int64(6_000)), Spent: ptr(price * filled)},
			{UUID: "same-sale", ItemID: 554, ItemName: "Fire rune", Price: price + 20, QtyFilled: 4, QtyTotal: 4,
				State: "SOLD", PostedAtMs: ptr(int64(6_100)), CompletedAtMs: ptr(int64(6_200))},
		}, 6_300)
		if err != nil {
			return err
		}
		observed, err := pf.Offers().UpsertObservationBatch(nil, []journal.ObservationRecord{
			{EventID: "same-event", OfferUUID: "same-buy", OfferSeq: 0, ObservedAtMs: 6_010, QtyFilled: filled,
				Spent: ptr(price * filled), State: "BUYING", Kind: "fill_change"},
		}, 6_400)
		if err != nil {
			return err
		}
		if err := errors.Join(
			pf.Offers().MarkNotified("same-buy", 6_500+int64(i)),
			pf.Overrides().SetOverride("same-sale", ptr([]string{"not_flip", "force_flip"}[i%2]), 6_600),
			pf.InsertDecision(journal.Decision{DecidedAtMs: 5_500, RecommendationID: served.RecommendationID, ItemID: 554,
				Action: "accept", Buy: price, Sell: price + 20, Qty: 10, NetUnit: 17.6,
				OfferUUID: ptr("same-buy"), DecisionID: ptr("same-decision")}),
		); err != nil {
			return err
		}
		if err := print("wrote "+owner.CharacterID, []any{served, merged, observed}); err != nil {
			return err
		}
	}

	for i, owner := range owners {
		pf, err := j.PortfolioFor(ctx, owner)
		if err != nil {
			return err
		}
		o, stranger := pf.Offers(), owners[(i+2)%len(owners)]
		all := map[string]any{}
		err = errors.Join(
			read(all, "recommendations", pf.AllRecommendations),
			read(all, "suggestions", func() (any, error) { return pf.LoadSuggestions(nil, nil) }),
			read(all, "served", func() (any, error) { return pf.ServedRecommendationForKey(ctx, "same-key") }),
			read(all, "decisions", pf.AllDecisions),
			read(all, "offers", o.AllOffers),
			read(all, "observations", o.AllObservationsByOffer),
			read(all, "holdings", o.HoldingQuantities),
			read(all, "last buy", func() (any, error) { return o.LastBuyPrice(554) }),
			read(all, "last sale", func() (any, error) { return o.LastSellPrice(554) }),
			read(all, "notified", func() (any, error) { return o.AlreadyNotified([]string{"same-buy", "same-sale"}) }),
			read(all, "personal", func() (any, error) { return o.PersonalHistory(ctx, 0) }),
			read(all, "overrides", pf.Overrides().AllOverrides),
			read(all, "foreign recommendation", func() (any, error) {
				return pf.GetRecommendation(recommendations[stranger.CharacterID])
			}),
			read(all, "foreign character", func() (any, error) {
				_, err := j.PortfolioFor(ctx, journal.PortfolioOwner{UserID: owner.UserID, CharacterID: stranger.CharacterID})
				if errors.Is(err, journal.ErrCharacterNotFound) {
					return "not found", nil
				}
				return nil, fmt.Errorf("opened as %v", err)
			}),
		)
		if err != nil {
			return err
		}
		if err := print("read "+owner.CharacterID, all); err != nil {
			return err
		}
	}
	return nil
}

func read[T any](all map[string]any, name string, from func() (T, error)) error {
	v, err := from()
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	all[name] = v
	return nil
}
