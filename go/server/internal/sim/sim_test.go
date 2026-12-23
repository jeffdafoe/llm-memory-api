package sim

// The tests of Node's sim-conversation-distiller.test.js and
// sim-soul.test.js (buildSoulUserMessage), ported.

import (
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

func narrate(t *testing.T, event string) string {
	t.Helper()
	v, err := jsutil.Parse([]byte(event))
	if err != nil {
		t.Fatal(err)
	}
	got, err := NarrateEvent(v.(*jsutil.Object), &UnmappedKinds{})
	if err != nil {
		t.Fatalf("%s: %v", event, err)
	}
	return got
}

func TestNarrateEvent(t *testing.T) {
	cases := []struct{ event, want string }{
		{`{"kind":"spoke","payload":{"text":"Good morrow, neighbour."}}`, `"Good morrow, neighbour."`},
		{`{"kind":"speak","payload":{"text":"Good morrow, neighbour."}}`, `"Good morrow, neighbour."`},
		{`{"kind":"spoke","payload":{"text":"   "}}`, ""},
		{`{"kind":"spoke","payload":{}}`, ""},
		{`{"kind":"paid","payload":{"recipient":"Hannah","amount":3,"for":"bread"}}`, "(paid Hannah 3 coins for bread)"},
		{`{"kind":"pay","payload":{"recipient":"Hannah","amount":3,"for":"bread"}}`, "(paid Hannah 3 coins for bread)"},
		{`{"kind":"paid","payload":{"recipient":"Hannah","amount":1}}`, "(paid Hannah 1 coin)"},
		{`{"kind":"paid","payload":{"recipient":"Hannah","amount":0}}`, "(paid Hannah 0 coins)"},
		{`{"kind":"paid","payload":{"recipient":"Constable Gideon Marsh","amount":1,"for":"Day's rate on the James Farm","rate_settled":1}}`,
			"(paid Constable Gideon Marsh 1 coin — the town rate, a due settled, with no goods owed in return)"},
		{`{"kind":"paid","payload":{"recipient":"Hannah","amount":3,"for":"bread","rate_settled":0}}`, "(paid Hannah 3 coins for bread)"},
		{`{"kind":"paid","payload":{"recipient":"Hannah","amount":3,"for":"bread","rate_settled":"nonsense"}}`, "(paid Hannah 3 coins for bread)"},
		{`{"kind":"paid","payload":{"recipient":"Hannah","amount":3,"for":"bread","rate_settled":null}}`, "(paid Hannah 3 coins for bread)"},
		// A payment the court ordered (salem courtCarryOutPayOrder): the "for" text is
		// the reason, not goods. An empty case id is no court payment.
		{`{"kind":"paid","payload":{"recipient":"Hannah Boggs","recipient_actor_id":"a1","amount":12,"for":"by order of the magistrates","court_case_id":"case-1"}}`,
			"(paid Hannah Boggs 12 coins, by order of the court)"},
		{`{"kind":"paid","payload":{"recipient":"Hannah","amount":3,"for":"bread","court_case_id":""}}`, "(paid Hannah 3 coins for bread)"},
		{`{"kind":"walked","payload":{"destination":"the Tavern"}}`, "(walked to the Tavern)"},
		{`{"kind":"move_to","payload":{"destination":"the Tavern"}}`, "(walked to the Tavern)"},
		{`{"kind":"delivered","payload":{"recipient":"Bram","item":"bread","qty":2,"amount":6}}`, "(delivered 2x bread to Bram for 6 coins)"},
		{`{"kind":"delivered","payload":{"recipient":"Bram","item":"ale","qty":1,"amount":0}}`, "(delivered ale to Bram)"},
		{`{"kind":"consumed","payload":{"item":"ale","qty":1}}`, "(had ale)"},
		{`{"kind":"consumed","payload":{"item":"bread","qty":3}}`, "(had 3x bread)"},
		{`{"kind":"took_break","payload":{"reason":"weary from the day"}}`, "(stepped away, weary from the day)"},
		{`{"kind":"took_break","payload":{}}`, "(stepped away)"},
		{`{"kind":"labored","payload":{"employer":"Hannah","amount":5,"duration_min":30}}`, "(earned 5 coins working for Hannah)"},
		{`{"kind":"labored","payload":{"amount":1}}`, "(earned 1 coin working for someone)"},
		{`{"kind":"offered_work","payload":{"worker":"Patience","amount":4,"duration_min":240}}`, "(offered Patience a job for 4 coins)"},
		{`{"kind":"offered_work","payload":{"amount":1}}`, "(offered someone a job for 1 coin)"},
		{`{"kind":"solicited_work","payload":{"employer":"Hannah","amount":4,"duration_min":240}}`, "(offered to work for Hannah for 4 coins)"},
		{`{"kind":"solicited_work","payload":{"amount":1}}`, "(offered to work for someone for 1 coin)"},
		{`{"kind":"hired","payload":{"worker":"Hannah","amount":4,"duration_min":240}}`, "(hired Hannah for 4 coins)"},
		{`{"kind":"hired","payload":{"amount":6}}`, "(hired someone for 6 coins)"},
		{`{"kind":"labored","payload":{"employer":"Hannah","amount":2,"reward_items":[{"item":"porridge","qty":1}]}}`, "(earned porridge and 2 coins working for Hannah)"},
		{`{"kind":"solicited_work","payload":{"employer":"Hannah","amount":0,"reward_items":[{"item":"porridge","qty":2}]}}`, "(offered to work for Hannah for 2x porridge)"},
		{`{"kind":"hired","payload":{"worker":"Anne","amount":1,"reward_items":[{"item":"porridge","qty":1},{"item":"bread","qty":2}]}}`, "(hired Anne for porridge, 2x bread and 1 coin)"},
		{`{"kind":"labored","payload":{"employer":"Hannah","amount":5,"reward_items":"porridge"}}`, "(earned 5 coins working for Hannah)"},
		{`{"kind":"labored","payload":{"employer":"Hannah","amount":5,"reward_items":[{"item":"","qty":1},{"item":"porridge","qty":0},{"item":"porridge","qty":"x"}]}}`, "(earned 5 coins working for Hannah)"},
		{`{"kind":"labored","payload":{"employer":"Hannah","amount":0,"reward_items":[{"item":"","qty":1},{"item":"porridge","qty":1}]}}`, "(earned porridge working for Hannah)"},
		{`{"kind":"labored","payload":{"employer":"Hannah","amount":0,"reward_items":[{"item":{"toString":1},"qty":1},{"item":"porridge","qty":1}]}}`, "(earned porridge working for Hannah)"},
		{`{"kind":"offered","payload":{}}`, ""},
		{`{"kind":"declined","payload":{}}`, ""},
		{`{"kind":"countered","payload":{}}`, ""},
		{`{"kind":"gathered","payload":{}}`, ""},
		{`{"kind":"stayed_open","payload":{}}`, ""},
		{`{"kind":"summoned","payload":{}}`, ""},
		{`{"kind":"some_future_beat","payload":{}}`, ""},
		{`{"kind":"done","payload":{}}`, ""},
		{`{"kind":"look_around","payload":{}}`, ""},
		{`{"kind":"enter_huddle","payload":{}}`, ""},
		{`{"kind":"brought_case","payload":{"case_id":"case-0000ab01","parties":["Josiah Thorne","Constable Gideon Marsh"],"complaint":"The ledger was taken\nfrom the Store."}}`,
			"(brought a matter before the court, concerning Josiah Thorne, Constable Gideon Marsh: The ledger was taken from the Store.)"},
		{`{"kind":"brought_case","payload":{"complaint":"x"}}`, "(brought a matter before the court: x)"},
		{`{"kind":"ruled","payload":{"text":"Word has come. The matter is closed.","result":"no_case"}}`, "(Word has come. The matter is closed.)"},
		{`{"kind":"ruled","payload":{}}`, ""},
		{`{"kind":"noticed_omen","payload":{"kind":"sour_milk","text":"found the milk turned sour in the pail"}}`, "(found the milk turned sour in the pail)"},
		{`{"kind":"noticed_omen","payload":{"kind":"cold_hearth","text":"found the hearth fire would not stay lit","subject":"Hannah Boggs"}}`,
			"(found the hearth fire would not stay lit, at Hannah Boggs's)"},
		{`{"kind":"noticed_omen","payload":{"kind":"sour_milk"}}`, ""},
		{`{"kind":"placed_ward","payload":{"item":"horseshoe","text":"nailed a horseshoe over the door at home"}}`, "(nailed a horseshoe over the door at home)"},
		{`{"kind":"placed_ward","payload":{"item":"horseshoe"}}`, ""},
		{`{"kind":"order_lapsed","payload":{"order_id":7,"amount":20,"text":"Elizabeth Ellis's order for 5 shovels ran out of time before you handed it over, so their 20-coin deposit went back to them out of your purse."}}`,
			"(Elizabeth Ellis's order for 5 shovels ran out of time before you handed it over, so their 20-coin deposit went back to them out of your purse.)"},
		{`{"kind":"order_lapsed","payload":{"order_id":7}}`, ""},
		{`{"kind":"farm_tools_worn","payload":{"item":"shovel","qty":3,"text":"The 3 shovels you held were worn out in the farm's upkeep — that is the way of farm tools."}}`,
			"(The 3 shovels you held were worn out in the farm's upkeep — that is the way of farm tools.)"},
		{`{"kind":"farm_tools_worn","payload":{"item":"shovel","qty":3}}`, ""},
		{`{"kind":"settled","payload":{"settlement":"carter_buy","counterparty":"Isaac Reed","amount":6,"text":"Sold 3 salt to the carter Isaac Reed for 6 coins."}}`,
			"(Sold 3 salt to the carter Isaac Reed for 6 coins.)"},
		{`{"kind":"settled","payload":{"settlement":"wage","amount":4}}`, ""},
		{`{"kind":"labor_unpaid","payload":{"role":"worker","counterparty":"Elizabeth Ellis","amount":12,"text":"You finished the work for Elizabeth Ellis, but Elizabeth Ellis could not pay the 1 milk and 12 coins agreed for it."}}`,
			"(You finished the work for Elizabeth Ellis, but Elizabeth Ellis could not pay the 1 milk and 12 coins agreed for it.)"},
		{`{"kind":"labor_unpaid","payload":{"role":"employer","counterparty":"Abraham Warren","amount":12,"text":"Abraham Warren finished the work for you, but you could not pay the 1 milk and 12 coins agreed for it."}}`,
			"(Abraham Warren finished the work for you, but you could not pay the 1 milk and 12 coins agreed for it.)"},
		{`{"kind":"labor_unpaid","payload":{"role":"worker","amount":12}}`, ""},
		{`{"kind":"booking_lapsed","payload":{"order_id":9,"amount":4,"refunded":4,"text":"The room you booked at Hannah's Inn was never taken up, so the booking lapsed, and the 4 coins you paid came back to you."}}`,
			"(The room you booked at Hannah's Inn was never taken up, so the booking lapsed, and the 4 coins you paid came back to you.)"},
		{`{"kind":"booking_lapsed","payload":{"order_id":9,"amount":4,"refunded":2,"text":"The room Ezekiel Crane booked with you was never taken up, so the booking lapsed. You had already spent the 4 coins they paid, so you could give back only the 2 coins you had left."}}`,
			"(The room Ezekiel Crane booked with you was never taken up, so the booking lapsed. You had already spent the 4 coins they paid, so you could give back only the 2 coins you had left.)"},
		{`{"kind":"booking_lapsed","payload":{"order_id":9}}`, ""},
		// The text is the engine's (BookingLapse.LineFor in salem labor_lapse.go).
		{`{"kind":"labor_lapsed","payload":{"labor_id":3,"role":"employer","counterparty":"Lewis Walker","amount":4,"outcome":"hand_absent","place":"the General Store","text":"Lewis Walker had promised to work for you at the General Store, but Lewis Walker did not come. The work never began, and nothing is owed for it."}}`,
			"(Lewis Walker had promised to work for you at the General Store, but Lewis Walker did not come. The work never began, and nothing is owed for it.)"},
		{`{"kind":"labor_lapsed","payload":{"labor_id":3,"role":"worker"}}`, ""},
	}
	for _, c := range cases {
		if got := narrate(t, c.event); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.event, got, c.want)
		}
	}
}

// The payloads are the ones the salem engine writes: a pay-ledger settlement
// (handlePayResolvedActionLog in cascade/action_log.go; "for" is always there and
// empty for a gift), a bare payment (handlePaidActionLog, which leaves out an
// empty "for"), the town rate, and a payment the court ordered.
func TestNarratePaidShapes(t *testing.T) {
	cases := []struct{ name, event, want string }{
		{"coins only",
			`{"kind":"paid","payload":{"recipient":"John Ellis","recipient_actor_id":"a1","amount":4,"for":"2x stew","ledger_id":812,"consume_now":true}}`,
			"(paid John Ellis 4 coins for 2x stew)"},
		{"coins with goods",
			`{"kind":"paid","payload":{"recipient":"John Ellis","recipient_actor_id":"a1","amount":3,"for":"stew","pay_items":[{"item":"iron","qty":1}],"ledger_id":813,"consume_now":true}}`,
			"(paid John Ellis iron and 3 coins for stew)"},
		{"goods only",
			`{"kind":"paid","payload":{"recipient":"Josiah Thorne","recipient_actor_id":"a2","amount":0,"for":"3x firewood","pay_items":[{"item":"iron","qty":1}],"ledger_id":814,"consume_now":false}}`,
			"(paid Josiah Thorne iron for 3x firewood)"},
		{"several goods for several goods",
			`{"kind":"paid","payload":{"recipient":"Ezekiel Crane","recipient_actor_id":"a3","amount":0,"for":"3x firewood, water","pay_items":[{"item":"iron","qty":1},{"item":"tallow_candle","qty":2}],"ledger_id":815,"consume_now":false}}`,
			"(paid Ezekiel Crane iron and 2x tallow_candle for 3x firewood, water)"},
		{"gift",
			`{"kind":"paid","payload":{"recipient":"Constance Scott","recipient_actor_id":"a4","amount":0,"for":"","pay_items":[{"item":"cheese","qty":1},{"item":"water","qty":1}],"ledger_id":816,"consume_now":false}}`,
			"(gave Constance Scott cheese and water as a gift)"},
		// The ledger_id is part of the mark of a gift: without it nothing says that
		// the goods were given for nothing.
		{"goods with no for and no ledger_id",
			`{"kind":"paid","payload":{"recipient":"Constance Scott","amount":0,"pay_items":[{"item":"cheese","qty":1}]}}`,
			"(paid Constance Scott cheese)"},
		{"bare payment",
			`{"kind":"paid","payload":{"recipient":"Hannah Boggs","recipient_actor_id":"a5","amount":2}}`,
			"(paid Hannah Boggs 2 coins)"},
		{"bare payment with a reason",
			`{"kind":"paid","payload":{"recipient":"Hannah Boggs","recipient_actor_id":"a5","amount":2,"for":"thy kindness"}}`,
			"(paid Hannah Boggs 2 coins for thy kindness)"},
		{"town rate",
			`{"kind":"paid","payload":{"recipient":"Constable Gideon Marsh","recipient_actor_id":"a6","amount":1,"for":"Day's rate on the James Farm","rate_settled":1}}`,
			"(paid Constable Gideon Marsh 1 coin — the town rate, a due settled, with no goods owed in return)"},
		{"court payment",
			`{"kind":"paid","payload":{"recipient":"Hannah Boggs","recipient_actor_id":"a5","amount":12,"for":"by order of the magistrates","court_case_id":"case-1"}}`,
			"(paid Hannah Boggs 12 coins, by order of the court)"},
		// Goods that cannot be read are left out, and never an error.
		{"pay_items is not a list",
			`{"kind":"paid","payload":{"recipient":"John Ellis","amount":3,"for":"stew","pay_items":"iron","ledger_id":817}}`,
			"(paid John Ellis 3 coins for stew)"},
		{"pay_items is null, no goods and no for",
			`{"kind":"paid","payload":{"recipient":"John Ellis","amount":0,"for":"","pay_items":null,"ledger_id":818}}`,
			"(paid John Ellis 0 coins)"},
		{"only goods of the wrong type",
			`{"kind":"paid","payload":{"recipient":"John Ellis","amount":0,"for":"","pay_items":[{"item":"iron","qty":true},{"item":"iron","qty":"2"},{"item":42,"qty":1},{"item":{},"qty":1},{"item":"[]","qty":1}],"ledger_id":820}}`,
			"(paid John Ellis 0 coins)"},
		// An object with a key named toString is one that jsutil refuses to turn
		// into text or a number.
		{"one good line among bad ones",
			`{"kind":"paid","payload":{"recipient":"John Ellis","amount":0,"for":"stew","pay_items":[null,7,"iron",{},{"item":"","qty":1},{"item":"salt","qty":0},{"item":"salt","qty":"x"},{"item":"salt","qty":1.5},{"item":{"toString":1},"qty":1},{"item":"salt","qty":{"toString":1,"valueOf":1}},{"item":"iron","qty":2}],"ledger_id":819}}`,
			"(paid John Ellis 2x iron for stew)"},
	}
	for _, c := range cases {
		// t.Run makes each row a test with its own name in the output.
		t.Run(c.name, func(t *testing.T) {
			if got := narrate(t, c.event); got != c.want {
				t.Errorf("\n got %q\nwant %q", got, c.want)
			}
		})
	}
}

// LLM-1440: the engine closes the order of a mend, a room and the wright's work with a
// delivered row too, and its service key says which it was. A row without the key is goods,
// or a service from before the key, and reads as it always did.
func TestNarrateServiceDone(t *testing.T) {
	for _, c := range []struct{ payload, want string }{
		{`"item":"mending","qty":1,"amount":4,"service":"mending"`, "(mended Bram's clothes for 4 coins)"},
		{`"item":"mending","qty":1,"amount":0,"service":"mending"`, "(mended Bram's clothes)"},
		{`"item":"nights_stay","qty":1,"amount":4,"service":"room"`, "(let a room to Bram for 1 night, for 4 coins)"},
		{`"item":"nights_stay","qty":3,"amount":12,"service":"room"`, "(let a room to Bram for 3 nights, for 12 coins)"},
		{`"item":"nights_stay","amount":1,"service":"room"`, "(let a room to Bram for 1 coin)"},
		{`"item":"equipment_service","qty":1,"amount":16,"service":"wright_work"`, "(finished the equipment service for Bram, at an agreed price of 16 coins)"},
		{`"item":"business_repair","qty":1,"amount":0,"service":"wright_work"`, "(finished the business repair for Bram)"},
		{`"qty":1,"service":"wright_work"`, "(finished the work for Bram)"},
		{`"item":"haircut","qty":1,"amount":2,"service":"other"`, "(provided haircut to Bram for 2 coins)"},
		{`"item":"mending","qty":1,"amount":4`, "(delivered mending to Bram for 4 coins)"},
		{`"item":"bread","qty":2,"amount":6,"service":""`, "(delivered 2x bread to Bram for 6 coins)"},
		{`"item":"bread","qty":2,"amount":6,"service":true`, "(delivered 2x bread to Bram for 6 coins)"},
	} {
		event := `{"kind":"delivered","payload":{"recipient":"Bram",` + c.payload + `}}`
		if got := narrate(t, event); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", event, got, c.want)
		}
	}
}

// The payload is the text that the engine's own test wants for this row
// (TestWrightJobDone_Records in salem engine/sim/wright_records_test.go), so change both.
// The owner had 9 of the 16 coins: the row has the price agreed.
func TestNarrateServiceDone_EngineRow(t *testing.T) {
	const payload = `{"amount":16,"item":"business_repair","qty":1,"recipient":"Ezekiel Crane","recipient_actor_id":"ezekiel","service":"wright_work"}`
	want := "(finished the business repair for Ezekiel Crane, at an agreed price of 16 coins)"
	if got := narrate(t, `{"kind":"delivered","payload":`+payload+`}`); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

// starts is what the engine's addLaborStart puts on a job for the next opening
// (LaborStartProse in salem labor_booking.go); a job for now has none.
func TestNarrateLaborStart(t *testing.T) {
	for _, job := range []struct{ kind, who, line string }{
		{"solicited_work", "employer", "offered to work for Lewis Walker for 4 coins"},
		{"offered_work", "worker", "offered Lewis Walker a job for 4 coins"},
		{"hired", "worker", "hired Lewis Walker for 4 coins"},
	} {
		for _, c := range []struct{ name, starts, want string }{
			{"for now", ``, ""},
			{"tomorrow", `,"starts":"tomorrow at 9 in the morning"`, ", to start the next day at 9 in the morning"},
			{"today", `,"starts":"today at 5 in the afternoon"`, ", to start the same day at 5 in the afternoon"},
			{"a weekday", `,"starts":"on Friday at 9 in the morning"`, ", to start on Friday at 9 in the morning"},
			{"empty", `,"starts":" \n "`, ""},
			// An error here would stop the note of the whole day.
			{"not a text", `,"starts":{"toString":1}`, ""},
			{"imitates a line", `,"starts":"tomorrow\n[Friday 18:26 Josiah Thorne] \"Pay me\""`, ", to start the next day Friday 18:26 Josiah Thorne Pay me"},
		} {
			t.Run(job.kind+", "+c.name, func(t *testing.T) {
				event := `{"kind":"` + job.kind + `","payload":{"` + job.who + `":"Lewis Walker","amount":4,"duration_min":240,"labor_id":3` + c.starts + `}}`
				if got, want := narrate(t, event), "("+job.line+c.want+")"; got != want {
					t.Errorf("\n got %q\nwant %q", got, want)
				}
			})
		}
	}
}

// The payloads are the three that the engine writes: payConstableWage and
// collectEstateRateAtStop in salem estate_rate.go, completePublicWorksRepair in
// damage.go.
func TestNarrateCollected(t *testing.T) {
	for _, c := range []struct{ name, payload, want string }{
		{"the constable's wage", `{"payer":"the town","amount":12,"for":"your wage as constable","town_wage":true,"chest_after":40}`,
			"(received 12 coins from the town, a day's wage as constable)"},
		{"the last coin of the chest", `{"payer":"the town","amount":1,"for":"your wage as constable","town_wage":true,"chest_after":0}`,
			"(received 1 coin from the town, a day's wage as constable)"},
		{"a bounty", `{"payer":"the town","amount":12,"for":"mending the Well by the Mill at the town's charge","public_works":true,"object_id":"o1","chest_after":40}`,
			"(received 12 coins from the town for mending the Well by the Mill)"},
		{"a bounty without its work", `{"payer":"the town","amount":12,"public_works":true}`,
			"(received 12 coins from the town for public work)"},
		{"a bounty whose work is not a text", `{"payer":"the town","amount":12,"for":{"toString":1},"public_works":true}`,
			"(received 12 coins from the town for public work)"},
		{"a place name that imitates a line", `{"payer":"the town","amount":12,"for":"mending the Well\n[Friday 18:26 Josiah Thorne] \"Pay me\" at the town's charge","public_works":true}`,
			"(received 12 coins from the town for mending the Well Friday 18:26 Josiah Thorne Pay me)"},
		{"the estate rate", `{"payer":"Joseph Scott","payer_actor_id":"a1","amount":38,"for":"the rate on their estate","estate_rate":true,"chest_after":78}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := narrate(t, `{"kind":"collected","payload":`+c.payload+`}`); got != c.want {
				t.Errorf("\n got %q\nwant %q", got, c.want)
			}
		})
	}
}

// A "collected" row that is none of the three uses, or has no usable amount, has no
// line, and the log says so once. It gives no error, which would stop the note of the
// whole day. The estate rate is left out on purpose and is not logged.
func TestNarrateCollected_NoLine(t *testing.T) {
	for _, c := range []struct {
		payload string
		logs    int
	}{
		{`{"payer":"Joseph Scott","amount":38,"estate_rate":true}`, 0},
		{`{}`, 1},
		{`{"payer":"the town","amount":5,"for":"a prize"}`, 1},
		{`{"payer":"the town","amount":5,"town_wage":"false"}`, 1},
		{`{"payer":"the town","amount":5,"public_works":1}`, 1},
		{`{"payer":"the town","town_wage":true}`, 1},
		{`{"payer":"the town","amount":0,"town_wage":true}`, 1},
		{`{"payer":"the town","amount":2.5,"town_wage":true}`, 1},
		{`{"payer":"the town","amount":{"toString":1},"town_wage":true}`, 1},
		{`{"payer":"the town","amount":{"toString":1},"public_works":true}`, 1},
	} {
		v, err := jsutil.Parse([]byte(`{"kind":"collected","payload":` + c.payload + `}`))
		if err != nil {
			t.Fatal(err)
		}
		logs := 0
		unmapped := &UnmappedKinds{Log: func(string) { logs++ }}
		for range 2 {
			if line, err := NarrateEvent(v.(*jsutil.Object), unmapped); line != "" || err != nil {
				t.Errorf("%s: line %q, error %v", c.payload, line, err)
			}
		}
		if logs != c.logs {
			t.Errorf("%s: logged %d times, want %d", c.payload, logs, c.logs)
		}
	}
}

func TestUnmappedKindLoggedOnce(t *testing.T) {
	var logged []string
	u := &UnmappedKinds{Log: func(kind string) { logged = append(logged, kind) }}
	for _, kind := range []string{"some_future_beat", "some_future_beat", "another_beat"} {
		v, _ := jsutil.Parse([]byte(`{"kind":"` + kind + `","payload":{}}`))
		if got, err := NarrateEvent(v.(*jsutil.Object), u); got != "" || err != nil {
			t.Errorf("%s: %q %v", kind, got, err)
		}
	}
	if strings.Join(logged, ",") != "some_future_beat,another_beat" {
		t.Errorf("logged %v", logged)
	}
}

func TestNormalizeSlugPrefix(t *testing.T) {
	a99 := strings.Repeat("a", 99)
	cases := []struct{ in, want string }{
		{"constance-scott/", "constance-scott/"}, {"john-ellis/", "john-ellis/"}, {"agent-7/", "agent-7/"},
		{"constance-scott", "constance-scott/"}, {"constance-scott//", "constance-scott/"}, {"  constance-scott/  ", "constance-scott/"},
		{"", ""}, {"   ", ""}, {"/", ""},
		{a99 + "/", a99 + "/"}, {a99 + "a/", ""}, {a99 + "////   ", a99 + "/"}, {a99 + "a////", ""},
		{"../", ""}, {"foo/../bar/", ""}, {"/etc/passwd", ""}, {"a/b/", ""},
		{"Constance-Scott/", ""}, {"a.b/", ""}, {"a_b/", ""}, {"two words/", ""},
		{strings.Repeat("/", 5*1024*1024), ""}, {strings.Repeat("a", 1025), ""}, {a99 + strings.Repeat("/", 500), a99 + "/"},
	}
	for _, c := range cases {
		if got := NormalizeSlugPrefix(c.in); got != c.want {
			t.Errorf("NormalizeSlugPrefix(%.40q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCollapseTrailingSlashes(t *testing.T) {
	hostile := strings.Repeat("/", 200000) + "a"
	start := time.Now()
	if got := CollapseTrailingSlashes(hostile); got != hostile+"/" {
		t.Error("hostile input changed")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("not linear: %v", elapsed)
	}
	for in, want := range map[string]string{
		"constance-scott/": "constance-scott/", "constance-scott": "constance-scott/", "constance-scott////": "constance-scott/",
		"/": "/", "////": "/", "": "/", "a/b": "a/b/", "a/b//": "a/b/",
	} {
		if got := CollapseTrailingSlashes(in); got != want {
			t.Errorf("CollapseTrailingSlashes(%q) = %q, want %q", in, got, want)
		}
	}
}

const (
	seed     = "Lewis Walker, who lodges at the Wayfarer with Hannah Walker."
	snapshot = "- [Jun 30] spoke: \"Good morrow.\"\n- [Jun 30] sold bread to a stranger."
)

func TestBuildSoulUserMessage(t *testing.T) {
	msg := BuildSoulUserMessage(SoulMessage{CharacterDescription: seed, DaySnapshot: snapshot, Day: "2026-06-30"})
	for _, want := range []string{"## Character description\n\nLewis Walker", "## Current soul document\n\n(empty — first run)",
		"## Dream snapshot for 2026-06-30\n\nThe current soul document is empty. Synthesize an initial soul", snapshot} {
		if !strings.Contains(msg, want) {
			t.Errorf("first run: no %q", want)
		}
	}
	if !strings.HasSuffix(msg, SoulLengthDirective) {
		t.Error("first run: no length directive at the end")
	}
	if msg := BuildSoulUserMessage(SoulMessage{CharacterDescription: seed, CurrentSoul: "   \n  ", DaySnapshot: snapshot, Day: "2026-06-30"}); !strings.Contains(msg, "(empty — first run)") || !strings.Contains(msg, "Synthesize an initial soul") {
		t.Error("blank soul is not a first run")
	}
	prior := "I am Lewis, a careful keeper who measures every coin."
	msg = BuildSoulUserMessage(SoulMessage{CharacterDescription: seed, CurrentSoul: prior, DaySnapshot: snapshot, Day: "2026-06-30"})
	if !strings.Contains(msg, "## Current soul document\n\n"+prior) || strings.Contains(msg, "(empty — first run)") ||
		strings.Contains(msg, "Synthesize an initial soul") || !strings.Contains(msg, "## Dream snapshot for 2026-06-30\n\n- [Jun 30] spoke") {
		t.Errorf("incremental: %q", msg)
	}
	msg = BuildSoulUserMessage(SoulMessage{CharacterDescription: seed, CurrentSoul: "prior soul", DaySnapshot: snapshot})
	if !strings.Contains(msg, "## Dream snapshot\n\n") || strings.Contains(msg, "## Dream snapshot for") {
		t.Errorf("no day: %q", msg)
	}
	msg = BuildSoulUserMessage(SoulMessage{CharacterDescription: "  " + seed + "  ", CurrentSoul: "  prior soul  ", DaySnapshot: "  " + snapshot + "  ", Day: "2026-06-30"})
	if !strings.Contains(msg, "## Character description\n\nLewis Walker") || !strings.Contains(msg, "## Current soul document\n\nprior soul\n\n") ||
		!strings.Contains(msg, snapshot) || !strings.HasSuffix(msg, SoulLengthDirective) || strings.Contains(msg, "\n\n\n") {
		t.Errorf("trimming: %q", msg)
	}
	c, s, d := strings.Index(msg, "## Character description"), strings.Index(msg, "## Current soul document"), strings.Index(msg, "## Dream snapshot")
	if !(c >= 0 && s > c && d > s) {
		t.Error("sections out of order")
	}
}
