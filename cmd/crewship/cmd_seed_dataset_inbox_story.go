package main

import (
	"regexp"
	"strings"
)

// inboxStory is the visible wording of one inbox sample. The idempotency keys
// (routine slug, run key, escalation source) never appear in the text a person
// reads: the slug is derived from Name so it stays stable and readable.
//
// All samples tell the day of Oakline Goods, a small shop that sells oak
// storage boxes. Alex is the lead agent; the supplier is Birchwood Timber and
// parcels leave with ParcelPoint.
type inboxStory struct {
	Name    string // routine, credential, page, crew or schedule name
	Reason  string // one-sentence ask or subject line
	Context string // body text explaining the situation and what to do
}

var slugUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// Slug is the stable machine key for the sample.
func (s inboxStory) Slug() string {
	return strings.Trim(slugUnsafe.ReplaceAllString(strings.ToLower(s.Name), "-"), "-")
}

const producerMarker = "Part of the daily running of the Oakline Goods shop."

var inboxStories = map[string]map[string]inboxStory{
	"escalation": {
		"open":    {Name: "Weekly supplier reorder"},
		"history": {Name: "Monday stock check"},
	},
	"run_needs_human": {
		"history": {Name: "Choose a delivery window"},
	},
	"webhook_fire_failed": {
		"open":    {Name: "Shop order webhook"},
		"history": {Name: "Courier tracking webhook"},
	},
	"schedule_circuit_breaker_tripped": {
		"open":    {Name: "Nightly stock sync"},
		"history": {Name: "Nightly price sync"},
	},
	"schedule_missed": {
		"open":    {Name: "Morning order digest"},
		"history": {Name: "Evening order digest"},
	},
	"routine_proposal": {
		"open":    {Name: "Back in stock email"},
		"history": {Name: "Weekend sale announcement"},
	},
	"routine_update": {
		"open": {Name: "Supplier invoice matched", Reason: "Invoice 4821 from Birchwood Timber (EUR 1,240) matches the 60 oak boards delivered on Tuesday.",
			Context: "Nothing to pay yet. Open it if the amount looks wrong."},
		"history": {Name: "Courier pickup confirmed", Reason: "ParcelPoint confirmed the pickup of 12 parcels for Tuesday at 8:30.",
			Context: "Labels are printed and the parcels are on the shelf by the door."},
	},
	"question": {
		"open": {Name: "Choose the oak delivery day", Reason: "Birchwood Timber can deliver the oak boards on Tuesday or Friday. Which day should I confirm?",
			Context: "Birchwood Timber answered our order for 60 oak boards. Tuesday is EUR 40 cheaper. Friday would hold up the 30 box orders waiting in the shop. Reply with the day you prefer and I will confirm it with them."},
		"history": {Name: "Choose the pallet size", Reason: "Should the next oak order go out as one pallet or two smaller ones?",
			Context: "One pallet is cheaper to ship, but the storeroom only fits half of it. Two pallets cost EUR 25 more."},
	},
	"link": {
		"open": {Name: "Approve the supplier price list", Reason: "May I open Birchwood Timber's new price list to compare it with our current prices?",
			Context: "Birchwood Timber sent a link to their 2027 price list. I would like to read it and report which boards got more expensive. I will not log in or download anything else."},
		"history": {Name: "Approve the courier rate card", Reason: "May I open ParcelPoint's rate card to check the cost of heavy parcels?",
			Context: "ParcelPoint changed the price for parcels over 15 kg. I want to see whether the large oak boxes are affected."},
	},
	"credential_request": {
		"open": {Name: "Courier portal login", Reason: "I need the ParcelPoint login to print shipping labels for today's orders.",
			Context: "Twelve orders are waiting for labels. I cannot print them without the courier account. The password goes straight into the vault and I only get a name to use it by."},
		"history": {Name: "Accounting inbox password", Reason: "I need the mailbox password to read supplier invoices.",
			Context: "Invoices arrive in the shared accounting mailbox. Without access I cannot match them to orders."},
	},
	"hire": {
		"open":    {Name: "Evening support agent", Reason: "Orders doubled since the spring sale. An extra support agent for the evening shift would clear the customer questions that wait overnight."},
		"history": {Name: "Returns helper", Reason: "Returns after the spring sale pile up. A temporary helper could handle refund requests until the end of the month."},
	},
	"skill_proposal": {
		"open":    {Name: "Check delivery window", Reason: "Use when comparing a customer's requested delivery window with what the courier offers."},
		"history": {Name: "Draft restock email", Reason: "Use when a sold-out product is back in stock and waiting customers should be told."},
	},
	"artifact_creation_held": {
		"open":    {Name: "Weekly sales summary", Reason: "One page with last week's orders, revenue and the best selling products."},
		"history": {Name: "Supplier price comparison", Reason: "A page that compares Birchwood Timber's prices with the two other suppliers."},
	},
	"autonomy_hold": {
		"open":    {Name: "Customer Support Desk", Reason: "A small crew to answer customer questions about orders and deliveries."},
		"history": {Name: "Supplier Relations", Reason: "A small crew to handle orders, invoices and questions to suppliers."},
	},
	"issue_ready": {
		"open":    {Name: "Approve the courier quote", Reason: "ParcelPoint quoted EUR 4.90 per parcel for next month. The task is ready for your sign-off."},
		"history": {Name: "Approve the packaging order", Reason: "The order for 500 cardboard boxes is ready for your sign-off."},
	},
	"credential_approval": {
		"open":    {Name: "Supplier portal read key", Reason: "I would like a read-only key for Birchwood Timber's portal to check their stock before I order."},
		"history": {Name: "Courier tracking key", Reason: "I would like a key to read parcel tracking from ParcelPoint so customers get delivery updates."},
	},
}

// storyBySlug finds the wording of the sample a stable slug belongs to.
func storyBySlug(slug string) inboxStory {
	for _, copies := range inboxStories {
		for _, s := range copies {
			if s.Slug() == slug {
				return s
			}
		}
	}
	return inboxStory{Name: slug}
}

// storyFor returns the wording for a sample; unknown samples fall back to a
// plain readable name instead of the internal key.
func storyFor(kind, copy string) inboxStory {
	if s, ok := inboxStories[kind][copy]; ok {
		return s
	}
	return inboxStory{Name: strings.ReplaceAll(strings.ReplaceAll(kind, "_", " "), ".", " ")}
}
