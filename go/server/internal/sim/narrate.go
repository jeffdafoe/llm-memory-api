package sim

import (
	"errors"
	"math"
	"strings"
	"sync"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// prop is v[key] on a parsed JSON value: a member of an object, else
// undefined (no field the distiller reads is a property of a primitive or
// of Object.prototype).
func prop(v any, key string) any {
	if o, ok := v.(*jsutil.Object); ok {
		return o.Value(key)
	}
	return jsutil.Undefined
}

// or is `a || b || …`: the first truthy value, else the last.
func or(vals ...any) any {
	for _, v := range vals[:len(vals)-1] {
		if jsutil.Truthy(v) {
			return v
		}
	}
	return vals[len(vals)-1]
}

// text is String(v || ”): "" for a falsy value, else String(v), with
// V8's TypeError for an object that cannot become a primitive.
func text(v any) (string, error) {
	if !jsutil.Truthy(v) {
		return "", nil
	}
	return jsutil.ValueString(v)
}

// collapse is .replace(/\s+/g, ' ').trim().
func collapse(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if jsutil.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return jsutil.Trim(b.String())
}

// SanitizeLabel is sanitizeLabel: a speaker, place or recipient with no
// brackets, double quotes or line breaks, so it cannot break the
// "[Day HH:MM Speaker]" line shape.
func SanitizeLabel(v any) (string, error) {
	s, err := text(v)
	if err != nil {
		return "", err
	}
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', '[', ']', '"':
			return ' '
		}
		return r
	}, s)
	return collapse(s), nil
}

// sanitizeSpeech escapes backslashes and double quotes and keeps the
// speech on one line, so the closing quote of the wrapper cannot be
// pre-empted.
func sanitizeSpeech(v any) (string, error) {
	s, err := text(v)
	if err != nil {
		return "", err
	}
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return collapse(s), nil
}

// sanitizeNarration keeps prose on one line and leaves its punctuation.
func sanitizeNarration(v any) (string, error) {
	s, err := text(v)
	if err != nil {
		return "", err
	}
	return collapse(s), nil
}

// noteMarks, with sanitizeSpeech after it, keeps a written text on one line inside
// one pair of plain double quote marks: a double quote mark, plain or curly,
// becomes a single one, and a control character or the "next line" character
// becomes a space (collapse handles the other line breaks). It guards the shape of
// the line only. What the words say is still the player's, true or not. The
// engine's QuoteWords (salem engine/sim/text.go) has the same rule for the same
// note in a villager's other prompts.
func noteMarks(r rune) rune {
	switch r {
	case '"', '“', '”', '„', '‟', '＂':
		return '\''
	case 0x7f, 0x85:
		return ' '
	}
	if r < 0x20 {
		return ' '
	}
	return r
}

// readNoteStart opens the line of a door note that the villager read.
const readNoteStart = "(read a note from "

// noteFromNobody stands for the name when the row has none.
const noteFromNobody = "someone"

// ReadNoteAuthor reports whether line is the narration of a read_note row, and the
// display name of the note's author ("" when the row had none). The words of a
// note are the author's claim, and a reader of the day note that takes a line in
// parentheses for a fact must know the difference. SanitizeLabel leaves no double
// quote mark in the name, so the first `: "` is always the end of it.
func ReadNoteAuthor(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, readNoteStart)
	if !ok {
		return "", false
	}
	author, _, ok := strings.Cut(rest, `: "`)
	if !ok || author == noteFromNobody {
		return "", ok
	}
	return author, true
}

func number(v any) (float64, error) { return jsutil.ValueNumber(v) }

// formatCoins is "1 coin" or "<n> coins", n the floor of a positive
// finite amount, else 0.
func formatCoins(amount any) (string, error) {
	raw, err := number(amount)
	if err != nil {
		return "", err
	}
	n := 0.0
	if !math.IsNaN(raw) && !math.IsInf(raw, 0) && raw > 0 {
		n = math.Floor(raw)
	}
	if n == 1 {
		return "1 coin", nil
	}
	return jsutil.NumberString(n) + " coins", nil
}

// formatItemQty is "ale" (qty <= 1) or "3x bread".
func formatItemQty(item, qty any) (string, error) {
	name, err := SanitizeLabel(or(item, "something"))
	if err != nil {
		return "", err
	}
	n, err := number(qty)
	if err != nil {
		return "", err
	}
	if !math.IsNaN(n) && !math.IsInf(n, 0) && n > 1 {
		return jsutil.NumberString(math.Floor(n)) + "x " + name, nil
	}
	return name, nil
}

// goodsParts is a list of goods from an engine row ([{"item","qty"}]) in
// words, one entry for each good: "ale", "3x bread". The engine always writes
// a text and a positive whole number. A line with anything else is left out,
// and so is every line when v is not a list. It returns no error on purpose:
// an error from NarrateEvent stops the note of the whole day, and one bad line
// of goods is not worth that.
func goodsParts(v any) []string {
	// The two-value form of a type assertion gives nil when v is not a list, and
	// a loop over nil runs zero times.
	items, _ := v.([]any)
	var parts []string
	for _, line := range items {
		// The real JSON types, not text() and number(): those follow JavaScript and
		// would read a qty of true as 1, which is goods that nobody gave.
		name, isText := prop(line, "item").(string)
		qty, isNumber := jsutil.AsFloat(prop(line, "qty"))
		if !isText || !isNumber || qty < 1 || qty != math.Trunc(qty) || math.IsInf(qty, 0) {
			continue
		}
		// A name with no usable character becomes "", and formatItemQty would call
		// that "something".
		name, err := SanitizeLabel(name)
		if err != nil || name == "" {
			continue
		}
		s, err := formatItemQty(name, qty)
		if err != nil {
			continue
		}
		parts = append(parts, s)
	}
	return parts
}

// formatTender is what one side gave: the goods, then the coins when there are
// any ("iron", "2x iron and 3 coins"). With no goods it is the coins alone, so
// an empty tender is "0 coins".
func formatTender(goods []string, amount any) (string, error) {
	n, err := number(amount)
	if err != nil {
		return "", err
	}
	if len(goods) > 0 && (math.IsNaN(n) || math.IsInf(n, 0) || n <= 0) {
		return joinAnd(goods), nil
	}
	coins, err := formatCoins(amount)
	if err != nil {
		return "", err
	}
	// A new slice, because append can write into the caller's one.
	return joinAnd(append(append([]string(nil), goods...), coins)), nil
}

// formatLaborReward is a labor reward's terms: the in-kind goods
// (reward_items) and the coins.
func formatLaborReward(p any) (string, error) {
	return formatTender(goodsParts(prop(p, "reward_items")), prop(p, "amount"))
}

// laborStart says when a job begins that was agreed for later, as the end of its
// line: ", to start the next day at 9 in the morning". "" for a job that begins at
// once, whose row has no "starts" (salem LLM-1352).
//
// The engine's words count from the day of the row ("tomorrow at 9 in the morning").
// The line is read later, and one log holds the evening of the day before too, so a
// reader could count "tomorrow" from the wrong day. "The next day" counts from the
// weekday at the head of the line. The engine's CourtJobStart does the same for the
// court record.
func laborStart(p any) string {
	// Only a real text: text() gives an error for some objects, and an error from
	// NarrateEvent stops the note of the whole day.
	starts, _ := prop(p, "starts").(string)
	starts, err := SanitizeLabel(starts)
	if err != nil || starts == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(starts, "tomorrow "); ok {
		starts = "the next day " + rest
	} else if rest, ok := strings.CutPrefix(starts, "today "); ok {
		starts = "the same day " + rest
	}
	return ", to start " + starts
}

// townCoin is the line of a "collected" row for coin that the villager had from the town
// chest for himself: the constable's wage (salem LLM-653) or the bounty for mending a
// public thing (LLM-654). "" for any other row. Like goodsParts it reads the real JSON
// types and gives no error, so that a bad row cannot stop the note of the whole day.
func townCoin(p any) string {
	amount, isNumber := jsutil.AsFloat(prop(p, "amount"))
	if !isNumber || amount < 1 || amount != math.Trunc(amount) || math.IsInf(amount, 0) {
		return ""
	}
	coins, err := formatCoins(amount)
	if err != nil {
		return ""
	}
	if prop(p, "town_wage") == true {
		// Not the row's "for" ("your wage as constable"): nobody is "you" here.
		return "(received " + coins + " from the town, a day's wage as constable)"
	}
	if prop(p, "public_works") == true {
		// "mending the Well by the Mill at the town's charge"
		work, _ := prop(p, "for").(string)
		work, err := SanitizeLabel(work)
		work = strings.TrimSuffix(work, " at the town's charge")
		if err != nil || work == "" {
			work = "public work"
		}
		return "(received " + coins + " from the town for " + work + ")"
	}
	return ""
}

// serviceDone is what the seller of a service did, from the service key of a delivered row
// (sim.ServiceKind in the engine). coins is "" or " for 4 coins".
func serviceDone(service, item, recipient, coins string, p any) string {
	switch service {
	case "mending":
		return "mended " + recipient + "'s clothes" + coins
	case "room":
		line := "let a room to " + recipient
		if nights, ok := jsutil.AsFloat(prop(p, "qty")); ok && nights >= 1 && !math.IsInf(nights, 0) {
			line += " for " + jsutil.NumberString(math.Floor(nights)) + " night"
			if math.Floor(nights) > 1 {
				line += "s"
			}
			if coins != "" {
				line += ","
			}
		}
		return line + coins
	case "wright_work":
		work := "work"
		if jsutil.Truthy(prop(p, "item")) {
			work = strings.ReplaceAll(item, "_", " ")
		}
		return "finished the " + work + " for " + recipient + strings.Replace(coins, " for ", ", at an agreed price of ", 1)
	}
	// "other", or a service that a newer engine knows and this build does not.
	return "provided " + item + " to " + recipient + coins
}

// joinAnd is "a", "a and b", "a, b and c".
func joinAnd(parts []string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// chorePhrasing is the object literal Node looked chore types up in. A
// type named like a member of Object.prototype found that member, whose
// String() is its source text.
var chorePhrasing = map[string]string{
	"well":                 "fetched water from the well",
	"outhouse":             "visited the outhouse",
	"shop":                 "ran an errand at the shop",
	"constructor":          "function Object() { [native code] }",
	"hasOwnProperty":       "function hasOwnProperty() { [native code] }",
	"isPrototypeOf":        "function isPrototypeOf() { [native code] }",
	"propertyIsEnumerable": "function propertyIsEnumerable() { [native code] }",
	"toLocaleString":       "function toLocaleString() { [native code] }",
	"toString":             "function toString() { [native code] }",
	"valueOf":              "function valueOf() { [native code] }",
	"__defineGetter__":     "function __defineGetter__() { [native code] }",
	"__defineSetter__":     "function __defineSetter__() { [native code] }",
	"__lookupGetter__":     "function __lookupGetter__() { [native code] }",
	"__lookupSetter__":     "function __lookupSetter__() { [native code] }",
	"__proto__":            "[object Object]",
}

// UnmappedKinds remembers the action types already logged as having no
// narration, so each is logged once per process. Log is set by the
// caller.
type UnmappedKinds struct {
	mu   sync.Mutex
	seen map[string]bool
	Log  func(kind string)
}

func (u *UnmappedKinds) note(kind string) {
	if u == nil {
		return
	}
	u.mu.Lock()
	first := !u.seen[kind]
	if u.seen == nil {
		u.seen = map[string]bool{}
	}
	u.seen[kind] = true
	u.mu.Unlock()
	if first && u.Log != nil {
		u.Log(kind)
	}
}

// NarrateEvent is narrateEvent: the transcript text of one engine event
// (speech in quotes, actions in parentheses), or "" for an event with no
// narrative (an empty speech, a kind that is left out on purpose, and any
// kind it does not know, which is logged once per kind).
//
// The kinds are the ActionType constants of the salem engine
// (engine/sim/action_log.go, and actionTypeEnterHuddle in court_room.go), and
// their fields are the Payload of each DurableActionLogRow there. The two
// repositories share no code. engineKinds in kinds_test.go is this side's copy of
// the list, kept by hand, and its test fails for a kind in it that has neither a
// line nor a place among those left out. A new kind that is not in the copy shows
// in the server log ("unmapped-kind"). move_to, chore, pay, object_refresh, speak, act,
// look_around and done are from the first engine.
func NarrateEvent(event *jsutil.Object, unmapped *UnmappedKinds) (string, error) {
	p := or(event.Value("payload"), jsutil.NewObject())
	kind, _ := event.Value("kind").(string)
	switch kind {
	case "move_to", "walked":
		dest, err := SanitizeLabel(or(prop(p, "destination"), prop(p, "structure_name"), "somewhere"))
		if err != nil {
			return "", err
		}
		return "(walked to " + dest + ")", nil
	case "chore":
		t, err := SanitizeLabel(or(prop(p, "type"), "an errand"))
		if err != nil {
			return "", err
		}
		if phrase, ok := chorePhrasing[t]; ok {
			return "(" + phrase + ")", nil
		}
		return "(ran an errand: " + t + ")", nil
	case "pay", "paid":
		recipient, err := SanitizeLabel(or(prop(p, "recipient"), prop(p, "recipient_name"), "someone"))
		if err != nil {
			return "", err
		}
		// LLM-607: a payment that discharged the town rate is narrated as
		// the due it was; the payer's own words for it are dropped.
		rate, err := number(prop(p, "rate_settled"))
		if err != nil {
			return "", err
		}
		coins, err := formatCoins(prop(p, "amount"))
		if err != nil {
			return "", err
		}
		if !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate > 0 {
			return "(paid " + recipient + " " + coins + " — the town rate, a due settled, with no goods owed in return)", nil
		}
		// LLM-1336: a payment the court ordered carries the id of its case. The
		// "for" text of such a row is the reason ("by order of the magistrates"),
		// not goods, so " for " in front of it makes a wrong sentence. The text is
		// also the same for every ruling, and "the magistrates" are only those in
		// Salem Town; "the court" fits them and the Magistrate who comes to the
		// village.
		if jsutil.Truthy(prop(p, "court_case_id")) {
			return "(paid " + recipient + " " + coins + ", by order of the court)", nil
		}
		forText, err := SanitizeLabel(or(prop(p, "for"), prop(p, "for_text"), ""))
		if err != nil {
			return "", err
		}
		// LLM-1416: pay_items are the goods the payer handed over, alone (a barter
		// has amount 0) or beside the coins. "for" is what came back.
		goods := goodsParts(prop(p, "pay_items"))
		given, err := formatTender(goods, prop(p, "amount"))
		if err != nil {
			return "", err
		}
		if forText != "" {
			return "(paid " + recipient + " " + given + " for " + forText + ")", nil
		}
		// A sale on the engine's pay ledger always names what was bought, so a
		// ledger row with goods and no "for" is a gift (the engine's courtPaidText
		// makes the same test). The empty "for" alone does not show it: a bare coin
		// payment can have one too, but has no ledger_id.
		if len(goods) > 0 && jsutil.Truthy(prop(p, "ledger_id")) {
			return "(gave " + recipient + " " + given + " as a gift)", nil
		}
		return "(paid " + recipient + " " + given + ")", nil
	case "object_refresh":
		refreshes, _ := prop(p, "refreshes").([]any)
		objectName, err := SanitizeLabel(or(prop(p, "object_name"), "something"))
		if err != nil {
			return "", err
		}
		var verbs []string
		for _, r := range refreshes {
			if r == nil {
				return "", errors.New("Cannot read properties of null (reading 'attribute')")
			}
			attr := prop(r, "attribute")
			switch attr {
			case "thirst":
				verbs = append(verbs, "drank")
			case "hunger":
				verbs = append(verbs, "ate")
			case "tiredness":
				verbs = append(verbs, "rested")
			default:
				s, err := SanitizeLabel(attr)
				if err != nil {
					return "", err
				}
				verbs = append(verbs, "drew on "+s)
			}
		}
		if len(verbs) == 0 {
			return "(arrived at " + objectName + ")", nil
		}
		return "(" + joinAnd(verbs) + " at " + objectName + ")", nil
	case "speak", "spoke":
		s, err := sanitizeSpeech(or(prop(p, "text"), ""))
		if err != nil || s == "" {
			return "", err
		}
		return `"` + s + `"`, nil
	case "act":
		verb, err := sanitizeNarration(or(prop(p, "verb_phrase"), ""))
		if err != nil || verb == "" {
			return "", err
		}
		return "(" + verb + ")", nil
	case "delivered":
		recipient, err := SanitizeLabel(or(prop(p, "recipient"), "someone"))
		if err != nil {
			return "", err
		}
		goods, err := formatItemQty(prop(p, "item"), prop(p, "qty"))
		if err != nil {
			return "", err
		}
		amount, err := number(prop(p, "amount"))
		if err != nil {
			return "", err
		}
		coins := ""
		if amount > 0 {
			c, err := formatCoins(prop(p, "amount"))
			if err != nil {
				return "", err
			}
			coins = " for " + c
		}
		// A service is no goods: nothing was handed over (salem LLM-1440). A row without
		// the key is from an engine before that change, or is goods. The amount is the
		// price agreed: the owner may not have had all of it when the wright finished.
		if service, _ := prop(p, "service").(string); service != "" {
			return "(" + serviceDone(service, goods, recipient, coins, p) + ")", nil
		}
		return "(delivered " + goods + " to " + recipient + coins + ")", nil
	case "consumed":
		goods, err := formatItemQty(prop(p, "item"), prop(p, "qty"))
		if err != nil {
			return "", err
		}
		return "(had " + goods + ")", nil
	case "took_break":
		reason, err := sanitizeNarration(or(prop(p, "reason"), ""))
		if err != nil {
			return "", err
		}
		if reason != "" {
			return "(stepped away, " + reason + ")", nil
		}
		return "(stepped away)", nil
	case "labored", "solicited_work":
		employer, err := SanitizeLabel(or(prop(p, "employer"), prop(p, "recipient"), ""))
		if err != nil {
			return "", err
		}
		if employer == "" {
			employer = "someone"
		}
		reward, err := formatLaborReward(p)
		if err != nil {
			return "", err
		}
		if kind == "labored" {
			return "(earned " + reward + " working for " + employer + ")", nil
		}
		return "(offered to work for " + employer + " for " + reward + laborStart(p) + ")", nil
	case "offered_work", "hired":
		worker, err := SanitizeLabel(or(prop(p, "worker"), prop(p, "recipient"), ""))
		if err != nil {
			return "", err
		}
		if worker == "" {
			worker = "someone"
		}
		reward, err := formatLaborReward(p)
		if err != nil {
			return "", err
		}
		if kind == "offered_work" {
			return "(offered " + worker + " a job for " + reward + laborStart(p) + ")", nil
		}
		return "(hired " + worker + " for " + reward + laborStart(p) + ")", nil
	case "brought_case":
		complaint, err := sanitizeNarration(or(prop(p, "complaint"), ""))
		if err != nil {
			return "", err
		}
		var parties []string
		if list, ok := prop(p, "parties").([]any); ok {
			for _, party := range list {
				s, err := SanitizeLabel(party)
				if err != nil {
					return "", err
				}
				if s != "" {
					parties = append(parties, s)
				}
			}
		}
		concerning := ""
		if len(parties) > 0 {
			concerning = ", concerning " + strings.Join(parties, ", ")
		}
		if complaint != "" {
			complaint = ": " + complaint
		}
		// The engine setting court_live (salem LLM-1320) decides if the court sits in
		// Salem Town or in the village. The row does not carry it, so name no place.
		return "(brought a matter before the court" + concerning + complaint + ")", nil
	// order_lapsed (salem LLM-993): a lapsed order's refund or forfeited deposit,
	// pre-rendered per party by the engine.
	// farm_tools_worn (salem LLM-1005): the shovels the daily farm-upkeep
	// assessment wore out of the owner's pack, pre-rendered by the engine.
	// settled (salem LLM-1018): the passive party's side of a settlement the
	// engine made outside its turn (a carter buy, a wage, a night's rent),
	// pre-rendered from that party's view by the engine.
	// labor_unpaid (salem LLM-1014): a finished job the employer could not pay,
	// one row per party (the worker unpaid, the employer who could not pay),
	// pre-rendered from that party's view by the engine.
	// booking_lapsed (salem LLM-1013): a room booking that was never taken up
	// and lapsed, one row per party (the guest, the keeper), with the refund or
	// kept deposit, pre-rendered from that party's view by the engine.
	// labor_lapsed (salem LLM-1352): a job agreed for the next opening that never
	// began, one row per party (the worker, the employer), pre-rendered from that
	// party's view by the engine.
	case "ruled", "placed_ward", "order_lapsed", "farm_tools_worn", "settled", "labor_unpaid", "booking_lapsed", "labor_lapsed":
		s, err := sanitizeNarration(or(prop(p, "text"), ""))
		if err != nil || s == "" {
			return "", err
		}
		return "(" + s + ")", nil
	case "noticed_omen":
		s, err := sanitizeNarration(or(prop(p, "text"), ""))
		if err != nil || s == "" {
			return "", err
		}
		subject, err := SanitizeLabel(or(prop(p, "subject"), ""))
		if err != nil {
			return "", err
		}
		if subject != "" {
			s += ", at " + subject + "'s"
		}
		return "(" + s + ")", nil
	case "read_note":
		// A note that a player left at the villager's door (salem LLM-19). The words
		// are the player's own, so they stand in quote marks that they cannot end.
		words, err := text(prop(p, "text"))
		if err != nil {
			return "", err
		}
		words, err = sanitizeSpeech(strings.Map(noteMarks, words))
		if err != nil || words == "" {
			return "", err
		}
		from, err := SanitizeLabel(prop(p, "from"))
		if err != nil {
			return "", err
		}
		if from == "" {
			from = noteFromNobody
		}
		return readNoteStart + from + `: "` + words + `")`, nil
	case "collected":
		// The estate rate that the constable takes from a keeper is left out on
		// purpose. The coin is the town's and never his own, and the keeper has a
		// "paid" row for it. A line about a levy also does harm: read as a payment for
		// which nothing came back, it became a standing grievance in a villager's
		// memory, and the constable paid the coin back (LLM-607).
		if prop(p, "estate_rate") == true {
			return "", nil
		}
		if line := townCoin(p); line != "" {
			return line, nil
		}
		// A use that this build does not know, or no usable amount: no line, but the
		// log below tells of it.

	// The kinds below are left out on purpose, and so is one use of "collected" above.

	// Nothing happened that is worth a memory. An enter_huddle row only marks who
	// sat and listened, so that the engine sends what he heard.
	case "enter_huddle", "look_around", "done":
		return "", nil
	// Steps of a haggle (salem LLM-283): the deal itself has a line, and an offer
	// that came to nothing must not read as one.
	case "offered", "declined", "countered":
		return "", nil
	// The daily round of a post, too frequent and too plain to remember (LLM-283
	// for the first two): gathering stock, staying open late, mending a worn
	// shop, closing up early.
	case "gathered", "stayed_open", "repairing", "closed_early":
		return "", nil
	// A finished batch and the materials it used (salem LLM-1538): the record is for the
	// court. Villagers do not read it, also not in the salem engine's own prompts.
	case "produced":
		return "", nil
	// The seller's refund for an order that lapsed: his order_lapsed or
	// booking_lapsed row tells it in words.
	case "refunded":
		return "", nil
	// Rows of a player's own character, and players do not dream.
	case "left_note", "pc_slept", "pc_woke", "pc_room_changed":
		return "", nil
	}
	unmapped.note(kind)
	return "", nil
}

// soulMessage is the /sim/soul writer's user message.
type SoulMessage struct {
	CharacterDescription, CurrentSoul, DaySnapshot, Day string
}

// BuildSoulUserMessage is sim-soul.js's buildSoulUserMessage: the same
// sections the nightly soul pass uses, with the first-run framing when the
// current soul is empty, and the length directive.
func BuildSoulUserMessage(m SoulMessage) string {
	empty := jsutil.Trim(m.CurrentSoul) == ""
	header := "## Dream snapshot"
	if m.Day != "" {
		header = "## Dream snapshot for " + m.Day
	}
	current := "(empty — first run)"
	if !empty {
		current = jsutil.Trim(m.CurrentSoul)
	}
	msg := "## Character description\n\n" + jsutil.Trim(m.CharacterDescription) + "\n\n" +
		"## Current soul document\n\n" + current + "\n\n" + header + "\n\n"
	if empty {
		msg += "The current soul document is empty. Synthesize an initial soul " +
			"from the day's material below; do not treat this as a single-day " +
			"incremental update.\n\n"
	}
	return msg + jsutil.Trim(m.DaySnapshot) + "\n\n" + SoulLengthDirective
}
