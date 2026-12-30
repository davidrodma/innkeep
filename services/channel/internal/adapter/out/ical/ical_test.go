package ical

import (
	"strings"
	"testing"

	"github.com/davidrodma/innkeep/pkg/kernel"
)

// Um calendário no formato exportado pelo Airbnb, com linha "dobrada"
// (continuação começando com espaço) e um bloqueio "Not available".
const airbnbCalendar = "BEGIN:VCALENDAR\r\n" +
	"PRODID:-//Airbnb Inc//Hosting Calendar 0.8.8//EN\r\n" +
	"VERSION:2.0\r\n" +
	"BEGIN:VEVENT\r\n" +
	"DTEND;VALUE=DATE:20261123\r\n" +
	"DTSTART;VALUE=DATE:20261120\r\n" +
	"UID:1418fb94e984-a1b2c3d4e5f6@airbnb.com\r\n" +
	"DESCRIPTION:Reservation URL: https://www.airbnb.com/hosting/reservations/details/HM\r\n" +
	" ABCDEF\\nPhone Number (Last 4 Digits): 1234\r\n" +
	"SUMMARY:Reserved\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\n" +
	"DTEND;VALUE=DATE:20261226\r\n" +
	"DTSTART;VALUE=DATE:20261224\r\n" +
	"UID:7f8e9d0c1b2a-blocked@airbnb.com\r\n" +
	"SUMMARY:Airbnb (Not available)\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func TestParseAirbnbCalendar(t *testing.T) {
	events, err := Parse([]byte(airbnbCalendar))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("esperados 2 eventos, obtidos %d", len(events))
	}
	first := events[0]
	if first.Start.String() != "2026-11-20" || first.End.String() != "2026-11-23" || first.Summary != "Reserved" {
		t.Fatalf("evento inesperado: %+v", first)
	}
	if !strings.Contains(first.Description, "HMABCDEF") {
		t.Fatalf("a linha dobrada deveria ser reunida: %q", first.Description)
	}
}

func TestSkipEchoOfOurOwnBlocks(t *testing.T) {
	events, _ := Parse([]byte(airbnbCalendar))
	// Data fixa anterior aos eventos do calendário de exemplo: o teste não
	// depende do dia em que roda.
	today := kernel.MustParseDate("2026-11-01")
	// Reimportar os bloqueios "Not available" criaria um eco infinito entre
	// o nosso calendário e o do Airbnb.
	if !skip("AIRBNB", events[1], today) {
		t.Fatal("bloqueio do Airbnb deveria ser ignorado")
	}
	if skip("AIRBNB", events[0], today) {
		t.Fatal("reserva do Airbnb não deveria ser ignorada")
	}
}

func TestSkipFinishedStays(t *testing.T) {
	events, _ := Parse([]byte(airbnbCalendar))
	reserved := events[0] // 2026-11-20 → 2026-11-23
	tests := []struct {
		name  string
		today string
		want  bool
	}{
		{"estadia futura é importada", "2026-11-01", false},
		{"dia do check-out ainda conta", "2026-11-23", false},
		{"estadia encerrada é ignorada", "2026-11-24", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := skip("AIRBNB", reserved, kernel.MustParseDate(tt.today)); got != tt.want {
				t.Fatalf("skip com hoje=%s: obtido %v, esperado %v", tt.today, got, tt.want)
			}
		})
	}
}

func TestRejectNonCalendar(t *testing.T) {
	if _, err := Parse([]byte("<html>login</html>")); err == nil {
		t.Fatal("conteúdo que não é iCal deveria falhar")
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	ranges := []Range{
		{From: kernel.MustParseDate("2026-11-20"), To: kernel.MustParseDate("2026-11-23")},
		{From: kernel.MustParseDate("2026-12-24"), To: kernel.MustParseDate("2026-12-26")},
	}
	encoded := Encode("InnKeep", "abcd1234", ranges)
	if !strings.Contains(string(encoded), "\r\n") {
		t.Fatal("o padrão iCalendar exige quebras de linha CRLF")
	}
	events, err := Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Start != ranges[0].From || events[0].End != ranges[0].To {
		t.Fatalf("ida e volta inesperada: %+v", events)
	}
	// UID estável: o mesmo período gera o mesmo identificador a cada exportação.
	if again, _ := Parse(Encode("InnKeep", "abcd1234", ranges)); again[0].UID != events[0].UID {
		t.Fatal("UID deveria ser estável entre exportações")
	}
}
