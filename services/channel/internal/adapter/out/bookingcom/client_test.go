package bookingcom

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/services/channel/internal/domain"
)

// fakeBooking imita os endpoints usados pelo adaptador e guarda o que recebeu.
type fakeBooking struct {
	mu       sync.Mutex
	requests map[string][]string
}

func newFake(t *testing.T, reservationsXML string) (*fakeBooking, *httptest.Server) {
	t.Helper()
	fake := &fakeBooking{requests: map[string][]string{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fake.mu.Lock()
		fake.requests[r.Method+" "+r.URL.Path] = append(fake.requests[r.Method+" "+r.URL.Path], string(body))
		fake.mu.Unlock()

		switch {
		case r.URL.Path == "/token-based-authentication/exchange":
			_, _ = w.Write([]byte(`{"jwt":"token-de-teste","ruid":"x"}`))
		case r.Header.Get("Authorization") != "Bearer token-de-teste":
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodGet && r.URL.Path == "/hotels/ota/OTA_HotelResNotif":
			_, _ = w.Write([]byte(reservationsXML))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`<OTA_HotelResModifyNotifRQ/>`))
		default:
			_, _ = w.Write([]byte(`<OK><Success/></OK>`))
		}
	}))
	t.Cleanup(server.Close)
	return fake, server
}

func connection(baseURL string) domain.Connection {
	return domain.Connection{
		ID: "conn-1", Channel: domain.ChannelBookingCom, Mode: domain.ModeAPI, ExternalPropertyID: "9000001",
		Credentials: domain.Credentials{ClientID: "id", ClientSecret: "secret"}, BaseURL: baseURL,
	}
}

func TestPushAvailabilityMergesRunsAndUsesInclusiveEnd(t *testing.T) {
	fake, server := newFake(t, "")
	client := New(server.Client())

	days := []domain.DayAvailability{
		{Date: kernel.MustParseDate("2026-11-20"), Available: 2},
		{Date: kernel.MustParseDate("2026-11-21"), Available: 2},
		{Date: kernel.MustParseDate("2026-11-22"), Available: 0},
		{Date: kernel.MustParseDate("2026-11-23"), Available: 300}, // acima do teto da API
	}
	err := client.PushAvailability(context.Background(), connection(server.URL), domain.Mapping{ExternalRoomID: "900101"}, days)
	if err != nil {
		t.Fatal(err)
	}

	sent := fake.requests["POST /hotels/ota/OTA_HotelAvailNotif"]
	if len(sent) != 1 {
		t.Fatalf("esperada 1 requisição de disponibilidade, houve %d", len(sent))
	}
	var message availNotif
	if err := xml.Unmarshal([]byte(sent[0]), &message); err != nil {
		t.Fatal(err)
	}
	items := message.Messages.Items
	// Dias 20 e 21 (mesmo valor) viram UM intervalo, com End inclusivo = 21.
	if len(items) != 3 || items[0].Control.Start != "2026-11-20" || items[0].Control.End != "2026-11-21" || *items[0].BookingLimit != 2 {
		t.Fatalf("intervalos inesperados: %+v", items)
	}
	if *items[2].BookingLimit != maxBookingLimit {
		t.Fatalf("o limite deveria ser truncado em %d: %d", maxBookingLimit, *items[2].BookingLimit)
	}
}

const reservationXML = `<?xml version="1.0" encoding="UTF-8"?>
<OTA_HotelResNotifRQ xmlns="http://www.opentravel.org/OTA/2003/05" Version="2.001">
  <HotelReservations>
    <HotelReservation>
      <RoomStays>
        <RoomStay IndexNumber="1">
          <RoomTypes><RoomType RoomTypeCode="900103"/></RoomTypes>
          <RoomRates>
            <RoomRate EffectiveDate="2026-11-20" RatePlanCode="1"/>
            <RoomRate EffectiveDate="2026-11-21" RatePlanCode="1"/>
          </RoomRates>
          <GuestCounts>
            <GuestCount Count="2" AgeQualifyingCode="10"/>
            <GuestCount Count="1" AgeQualifyingCode="8"/>
          </GuestCounts>
          <Total AmountAfterTax="33350" DecimalPlaces="2" CurrencyCode="BRL"/>
        </RoomStay>
      </RoomStays>
      <ResGlobalInfo>
        <HotelReservationIDs><HotelReservationID ResID_Value="4105896532" ResID_Type="14"/></HotelReservationIDs>
        <Profiles><ProfileInfo><Profile><Customer>
          <PersonName><GivenName>Ana</GivenName><Surname>Ribeiro</Surname></PersonName>
          <Email>ana@example.com</Email>
        </Customer></Profile></ProfileInfo></Profiles>
      </ResGlobalInfo>
    </HotelReservation>
  </HotelReservations>
</OTA_HotelResNotifRQ>`

func TestPullTranslatesReservation(t *testing.T) {
	fake, server := newFake(t, reservationXML)
	client := New(server.Client())

	result, err := client.Pull(context.Background(), connection(server.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Reservations) != 1 {
		t.Fatalf("esperada 1 reserva: %+v", result.Reservations)
	}
	r := result.Reservations[0]
	// Check-out = última diária + 1 dia (inferência documentada no adaptador).
	if r.ExternalID != "4105896532" || r.CheckIn.String() != "2026-11-20" || r.CheckOut.String() != "2026-11-22" {
		t.Fatalf("datas/ID inesperados: %+v", r)
	}
	if r.Adults != 2 || r.Children != 1 || r.TotalCents != 33350 || r.HolderName != "Ana Ribeiro" || r.ExternalRoomID != "900103" {
		t.Fatalf("tradução inesperada: %+v", r)
	}
	if got := fake.requests["GET /hotels/ota/OTA_HotelResNotif"]; len(got) != 1 {
		t.Fatalf("esperada 1 consulta de reservas novas: %d", len(got))
	}

	if err := client.Acknowledge(context.Background(), connection(server.URL), result.Reservations); err != nil {
		t.Fatal(err)
	}
	ack := fake.requests["POST /hotels/ota/OTA_HotelResNotif"]
	if len(ack) != 1 || !strings.Contains(ack[0], `ResID_Value="4105896532"`) {
		t.Fatalf("confirmação de recebimento inesperada: %v", ack)
	}
}

func TestToCentsHandlesDecimalPlaces(t *testing.T) {
	two, zero, three := 2, 0, 3
	tests := []struct {
		amount amount
		want   int64
	}{
		{amount{AfterTax: "13350", DecimalPlaces: &two}, 13350},
		{amount{AfterTax: "150", DecimalPlaces: &zero}, 15000},
		{amount{AfterTax: "133505", DecimalPlaces: &three}, 13350},
		{amount{BeforeTax: "9900"}, 9900},
		{amount{AfterTax: "12.50"}, 0}, // fora do formato da API
	}
	for _, tt := range tests {
		if got := toCents(tt.amount); got != tt.want {
			t.Errorf("toCents(%+v) = %d; esperado %d", tt.amount, got, tt.want)
		}
	}
}

func TestCancellationDetection(t *testing.T) {
	var cancelled hotelReservation
	cancelled.ResStatus = "Cancelled"
	cancelled.Global.IDs = append(cancelled.Global.IDs, struct {
		Value string `xml:"ResID_Value,attr"`
	}{Value: "4105896532"})
	translated := translate(cancelled, domain.ExternalModified)
	if len(translated) != 1 || translated[0].Kind != domain.ExternalCancelled {
		t.Fatalf("esperado cancelamento: %+v", translated)
	}
}
