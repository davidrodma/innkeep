// Package bookingcom é o adaptador de saída para a Connectivity API da
// Booking.com (mensagens OTA em XML).
//
// IMPORTANTE — leia antes de usar em produção:
//
//   - A Connectivity API só está disponível para "Connectivity Partners": é
//     preciso se cadastrar no Connectivity Portal (connect.booking.com), criar
//     uma "machine account" e passar pela certificação da Booking.com.
//   - Este adaptador segue a documentação pública consultada em novembro de
//     2026 (developers.booking.com/connectivity/docs): endpoints, autenticação
//     por token e formato das mensagens de disponibilidade e preço.
//   - Dois pontos NÃO estão descritos de forma explícita na documentação e
//     foram implementados por inferência — valide-os na certificação, com uma
//     propriedade de teste:
//     (1) a data de check-out de uma reserva (derivada da última diária + 1);
//     (2) como distinguir cancelamento de modificação em
//     OTA_HotelResModifyNotif (tratado como cancelamento quando a mensagem
//     não traz RoomStays ou traz ResStatus="Cancel").
//
// Enquanto a parceria não existe, use a sincronização por iCal (pacote ical).
// Em desenvolvimento, este adaptador fala com o simulador (tools/otasim).
package bookingcom

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/services/channel/internal/domain"
)

// Endereços de produção da Booking.com. A documentação separa os hosts:
// "supply-xml" para disponibilidade/preços e "secure-supply-xml" para reservas.
const (
	supplyURL = "https://supply-xml.booking.com"
	secureURL = "https://secure-supply-xml.booking.com"
	authURL   = "https://connectivity-authentication.booking.com"

	otaNamespace = "http://www.opentravel.org/OTA/2003/05"
	// maxBookingLimit: a API aceita no máximo 254 quartos por tipo.
	maxBookingLimit = 254
	maxResponseSize = 8 << 20
)

// Client fala com a Connectivity API.
type Client struct {
	http *http.Client

	mu     sync.Mutex
	tokens map[string]cachedToken
}

type cachedToken struct {
	jwt       string
	expiresAt time.Time
}

// New cria o adaptador.
func New(httpClient *http.Client) *Client {
	return &Client{http: httpClient, tokens: make(map[string]cachedToken)}
}

// endpoints devolve os três hosts usados. Com BaseURL definida (simulador),
// todos apontam para ela; os caminhos são os mesmos da API real.
func endpoints(connection domain.Connection) (supply, secure, auth string) {
	if connection.BaseURL != "" {
		return connection.BaseURL, connection.BaseURL, connection.BaseURL
	}
	return supplyURL, secureURL, authURL
}

// token obtém o JWT da conexão, reaproveitando-o enquanto for válido.
//
// A API troca client_id/client_secret por um token que vale 1 hora e limita a
// 30 trocas por hora — pedir um token novo a cada chamada estouraria o limite.
// Por isso o token fica em memória por 50 minutos.
func (c *Client) token(ctx context.Context, connection domain.Connection) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.tokens[connection.ID]; ok && time.Now().Before(cached.expiresAt) {
		return cached.jwt, nil
	}

	_, _, auth := endpoints(connection)
	body, _ := json.Marshal(map[string]string{
		"client_id": connection.Credentials.ClientID, "client_secret": connection.Credentials.ClientSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, auth+"/token-based-authentication/exchange", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("booking.com: autenticação: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("booking.com: autenticação recusada (HTTP %d)", resp.StatusCode)
	}
	var parsed struct {
		JWT string `json:"jwt"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.JWT == "" {
		return "", fmt.Errorf("booking.com: resposta de autenticação inesperada")
	}
	c.tokens[connection.ID] = cachedToken{jwt: parsed.JWT, expiresAt: time.Now().Add(50 * time.Minute)}
	return parsed.JWT, nil
}

// do executa uma chamada autenticada e devolve o corpo da resposta.
func (c *Client) do(ctx context.Context, connection domain.Connection, method, endpoint string, payload []byte) ([]byte, error) {
	jwt, err := c.token(ctx, connection)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept-Version", "1.1")
	if payload != nil {
		req.Header.Set("Content-Type", "application/xml")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("booking.com: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return nil, fmt.Errorf("booking.com: lendo resposta: %w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized {
		// Token rejeitado: descarta para que a próxima tentativa obtenha outro.
		c.mu.Lock()
		delete(c.tokens, connection.ID)
		c.mu.Unlock()
	}
	// A API responde erros de negócio em XML (<Errors><Error .../></Errors>),
	// às vezes com HTTP 200 e às vezes com 400.
	var envelope struct {
		Errors []struct {
			Code      string `xml:"Code,attr"`
			ShortText string `xml:"ShortText,attr"`
			Details   string `xml:"Details,attr"`
		} `xml:"Errors>Error"`
	}
	if xml.Unmarshal(raw, &envelope) == nil && len(envelope.Errors) > 0 {
		first := envelope.Errors[0]
		return nil, fmt.Errorf("booking.com: erro %s: %s %s", first.Code, first.ShortText, first.Details)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("booking.com: HTTP %d", resp.StatusCode)
	}
	return raw, nil
}

// ---------------------------------------------------------------------------
// Disponibilidade e preços (nós -> Booking.com)
// ---------------------------------------------------------------------------

type availNotif struct {
	XMLName   xml.Name      `xml:"OTA_HotelAvailNotifRQ"`
	Namespace string        `xml:"xmlns,attr"`
	Version   string        `xml:"Version,attr"`
	TimeStamp string        `xml:"TimeStamp,attr"`
	Messages  availMessages `xml:"AvailStatusMessages"`
}

type availMessages struct {
	HotelCode string         `xml:"HotelCode,attr,omitempty"`
	Items     []availMessage `xml:"AvailStatusMessage"`
}

type availMessage struct {
	BookingLimit  *int               `xml:"BookingLimit,attr,omitempty"`
	Control       applicationControl `xml:"StatusApplicationControl"`
	LengthsOfStay *lengthsOfStay     `xml:"LengthsOfStay,omitempty"`
	Restriction   *restrictionStatus `xml:"RestrictionStatus,omitempty"`
}

type applicationControl struct {
	Start        string `xml:"Start,attr"`
	End          string `xml:"End,attr"` // INCLUSIVA na API da Booking.com
	InvTypeCode  string `xml:"InvTypeCode,attr"`
	RatePlanCode string `xml:"RatePlanCode,attr,omitempty"`
}

type lengthsOfStay struct {
	Items []lengthOfStay `xml:"LengthOfStay"`
}

type lengthOfStay struct {
	Time              int    `xml:"Time,attr"`
	MinMaxMessageType string `xml:"MinMaxMessageType,attr"`
}

type restrictionStatus struct {
	Status string `xml:"Status,attr"` // Open | Close
}

// PushAvailability envia quantos quartos do tipo estão à venda por data.
//
// Dias consecutivos com o mesmo valor viram UM intervalo: uma estadia de 5
// noites gera uma mensagem, não cinco. Atenção ao detalhe: no InnKeep os
// intervalos são semiabertos [início, fim); na Booking.com a data End é
// INCLUSIVA. A conversão acontece aqui, na fronteira — é o papel do adaptador.
func (c *Client) PushAvailability(ctx context.Context, connection domain.Connection, mapping domain.Mapping, days []domain.DayAvailability) error {
	if len(days) == 0 {
		return nil
	}
	message := availNotif{Namespace: otaNamespace, Version: "1.0", TimeStamp: timestamp(),
		Messages: availMessages{HotelCode: connection.ExternalPropertyID}}

	start := 0
	for i := 1; i <= len(days); i++ {
		sameRun := i < len(days) && days[i].Available == days[start].Available && days[i-1].Date.AddDays(1).Equal(days[i].Date)
		if sameRun {
			continue
		}
		limit := min(max(days[start].Available, 0), maxBookingLimit)
		message.Messages.Items = append(message.Messages.Items, availMessage{
			BookingLimit: &limit,
			Control: applicationControl{
				Start: days[start].Date.String(), End: days[i-1].Date.String(), InvTypeCode: mapping.ExternalRoomID,
			},
		})
		start = i
	}

	supply, _, _ := endpoints(connection)
	return c.postXML(ctx, connection, supply+"/hotels/ota/OTA_HotelAvailNotif", message)
}

type rateNotif struct {
	XMLName   xml.Name     `xml:"OTA_HotelRateAmountNotifRQ"`
	Namespace string       `xml:"xmlns,attr"`
	Version   string       `xml:"Version,attr"`
	TimeStamp string       `xml:"TimeStamp,attr"`
	Messages  rateMessages `xml:"RateAmountMessages"`
}

type rateMessages struct {
	HotelCode string        `xml:"HotelCode,attr,omitempty"`
	Items     []rateMessage `xml:"RateAmountMessage"`
}

type rateMessage struct {
	Control applicationControl `xml:"StatusApplicationControl"`
	Amount  baseByGuestAmt     `xml:"Rates>Rate>BaseByGuestAmts>BaseByGuestAmt"`
}

type baseByGuestAmt struct {
	AmountAfterTax int64  `xml:"AmountAfterTax,attr"`
	DecimalPlaces  int    `xml:"DecimalPlaces,attr"`
	CurrencyCode   string `xml:"CurrencyCode,attr"`
}

// PushRates envia preços e restrições (estadia mínima, venda fechada).
//
// Sem plano tarifário mapeado (ExternalRateID) não há como enviar preços: a
// sincronização de tarifas fica desligada para o mapeamento, sem erro.
func (c *Client) PushRates(ctx context.Context, connection domain.Connection, mapping domain.Mapping, currency string, days []domain.DayRate) error {
	if len(days) == 0 || mapping.ExternalRateID == "" {
		return nil
	}
	supply, _, _ := endpoints(connection)

	// A documentação pede uma requisição de preços por mês-calendário.
	byMonth := make(map[string][]domain.DayRate)
	var months []string
	for _, day := range days {
		key := day.Date.String()[:7]
		if _, seen := byMonth[key]; !seen {
			months = append(months, key)
		}
		byMonth[key] = append(byMonth[key], day)
	}
	for _, month := range months {
		monthDays := byMonth[month]
		message := rateNotif{Namespace: otaNamespace, Version: "3.000", TimeStamp: timestamp(),
			Messages: rateMessages{HotelCode: connection.ExternalPropertyID}}
		start := 0
		for i := 1; i <= len(monthDays); i++ {
			sameRun := i < len(monthDays) && monthDays[i].PriceCents == monthDays[start].PriceCents &&
				monthDays[i-1].Date.AddDays(1).Equal(monthDays[i].Date)
			if sameRun {
				continue
			}
			message.Messages.Items = append(message.Messages.Items, rateMessage{
				Control: applicationControl{
					Start: monthDays[start].Date.String(), End: monthDays[i-1].Date.String(),
					InvTypeCode: mapping.ExternalRoomID, RatePlanCode: mapping.ExternalRateID,
				},
				// DecimalPlaces="2": o valor vai em centavos (15000 = 150,00).
				Amount: baseByGuestAmt{AmountAfterTax: monthDays[start].PriceCents, DecimalPlaces: 2, CurrencyCode: currency},
			})
			start = i
		}
		if err := c.postXML(ctx, connection, supply+"/hotels/ota/OTA_HotelRateAmountNotif", message); err != nil {
			return err
		}
	}

	// Restrições vão pela mensagem de disponibilidade, por plano tarifário.
	restrictions := availNotif{Namespace: otaNamespace, Version: "1.0", TimeStamp: timestamp(),
		Messages: availMessages{HotelCode: connection.ExternalPropertyID}}
	start := 0
	for i := 1; i <= len(days); i++ {
		sameRun := i < len(days) && days[i].MinStay == days[start].MinStay && days[i].Closed == days[start].Closed &&
			days[i-1].Date.AddDays(1).Equal(days[i].Date)
		if sameRun {
			continue
		}
		status := "Open"
		if days[start].Closed {
			status = "Close"
		}
		restrictions.Messages.Items = append(restrictions.Messages.Items, availMessage{
			Control: applicationControl{
				Start: days[start].Date.String(), End: days[i-1].Date.String(),
				InvTypeCode: mapping.ExternalRoomID, RatePlanCode: mapping.ExternalRateID,
			},
			LengthsOfStay: &lengthsOfStay{Items: []lengthOfStay{{Time: max(days[start].MinStay, 1), MinMaxMessageType: "SetMinLOS"}}},
			Restriction:   &restrictionStatus{Status: status},
		})
		start = i
	}
	return c.postXML(ctx, connection, supply+"/hotels/ota/OTA_HotelAvailNotif", restrictions)
}

func (c *Client) postXML(ctx context.Context, connection domain.Connection, endpoint string, message any) error {
	payload, err := xml.Marshal(message)
	if err != nil {
		return fmt.Errorf("booking.com: montando XML: %w", err)
	}
	_, err = c.do(ctx, connection, http.MethodPost, endpoint, append([]byte(xml.Header), payload...))
	return err
}

// ---------------------------------------------------------------------------
// Reservas (Booking.com -> nós)
// ---------------------------------------------------------------------------

type reservationsDocument struct {
	New      []hotelReservation `xml:"HotelReservations>HotelReservation"`
	Modified []hotelReservation `xml:"HotelResModifies>HotelResModify"`
}

type hotelReservation struct {
	ResStatus string     `xml:"ResStatus,attr"`
	RoomStays []roomStay `xml:"RoomStays>RoomStay"`
	Global    struct {
		IDs []struct {
			Value string `xml:"ResID_Value,attr"`
		} `xml:"HotelReservationIDs>HotelReservationID"`
		Total    amount `xml:"Total"`
		Customer struct {
			GivenName string `xml:"PersonName>GivenName"`
			Surname   string `xml:"PersonName>Surname"`
			Email     string `xml:"Email"`
			Phone     struct {
				Attr string `xml:"PhoneNumber,attr"`
				Text string `xml:"PhoneNumber"`
			} `xml:"Telephone"`
		} `xml:"Profiles>ProfileInfo>Profile>Customer"`
	} `xml:"ResGlobalInfo"`
}

type roomStay struct {
	RoomTypes []struct {
		Code string `xml:"RoomTypeCode,attr"`
	} `xml:"RoomTypes>RoomType"`
	RoomRates []struct {
		EffectiveDate string `xml:"EffectiveDate,attr"`
	} `xml:"RoomRates>RoomRate"`
	GuestCounts []struct {
		Count             int    `xml:"Count,attr"`
		AgeQualifyingCode string `xml:"AgeQualifyingCode,attr"`
	} `xml:"GuestCounts>GuestCount"`
	TimeSpan struct {
		Start string `xml:"Start,attr"`
		End   string `xml:"End,attr"`
	} `xml:"TimeSpan"`
	Total amount `xml:"Total"`
}

type amount struct {
	AfterTax      string `xml:"AmountAfterTax,attr"`
	BeforeTax     string `xml:"AmountBeforeTax,attr"`
	DecimalPlaces *int   `xml:"DecimalPlaces,attr"`
	CurrencyCode  string `xml:"CurrencyCode,attr"`
}

// Pull busca as reservas ainda não confirmadas: primeiro as novas, depois as
// modificadas/canceladas. A Booking.com mantém uma FILA por propriedade e
// repete cada mensagem até recebermos e confirmarmos (Acknowledge).
func (c *Client) Pull(ctx context.Context, connection domain.Connection, _ []domain.Mapping) (domain.PullResult, error) {
	_, secure, _ := endpoints(connection)
	query := ""
	if connection.ExternalPropertyID != "" {
		query = "?hotel_ids=" + url.QueryEscape(connection.ExternalPropertyID)
	}

	var result domain.PullResult
	for _, source := range []struct{ path, kind string }{
		{"/hotels/ota/OTA_HotelResNotif", domain.ExternalNew},
		{"/hotels/ota/OTA_HotelResModifyNotif", domain.ExternalModified},
	} {
		raw, err := c.do(ctx, connection, http.MethodGet, secure+source.path+query, nil)
		if err != nil {
			return domain.PullResult{}, err
		}
		var document reservationsDocument
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := xml.Unmarshal(raw, &document); err != nil {
				return domain.PullResult{}, fmt.Errorf("booking.com: XML de reservas inválido: %w", err)
			}
		}
		for _, reservation := range append(document.New, document.Modified...) {
			result.Reservations = append(result.Reservations, translate(reservation, source.kind)...)
		}
	}
	return result, nil
}

// translate converte uma reserva do formato OTA para o modelo neutro. Uma
// reserva com vários quartos (RoomStays) vira uma reserva interna por quarto.
func translate(reservation hotelReservation, kind string) []domain.ExternalReservation {
	if len(reservation.Global.IDs) == 0 {
		return nil
	}
	sourceID := reservation.Global.IDs[0].Value
	customer := reservation.Global.Customer
	holder := strings.TrimSpace(customer.GivenName + " " + customer.Surname)
	phone := customer.Phone.Attr
	if phone == "" {
		phone = strings.TrimSpace(customer.Phone.Text)
	}

	// Cancelamento: inferido (veja o aviso no topo do arquivo).
	if strings.Contains(strings.ToLower(reservation.ResStatus), "cancel") || len(reservation.RoomStays) == 0 {
		return []domain.ExternalReservation{{ExternalID: sourceID, SourceID: sourceID, Kind: domain.ExternalCancelled, HolderName: holder}}
	}

	var translated []domain.ExternalReservation
	for index, stay := range reservation.RoomStays {
		checkIn, checkOut, ok := stayDates(stay)
		if !ok || len(stay.RoomTypes) == 0 {
			continue
		}
		entry := domain.ExternalReservation{
			ExternalID: sourceID, SourceID: sourceID, Kind: kind,
			ExternalRoomID: stay.RoomTypes[0].Code, CheckIn: checkIn, CheckOut: checkOut,
			HolderName: holder, Email: strings.TrimSpace(customer.Email), Phone: phone,
		}
		if index > 0 {
			entry.ExternalID = fmt.Sprintf("%s-%d", sourceID, index+1)
		}
		for _, count := range stay.GuestCounts {
			if count.AgeQualifyingCode == "8" { // 8 = criança, 10 = adulto
				entry.Children += count.Count
			} else {
				entry.Adults += count.Count
			}
		}
		total := stay.Total
		if total.AfterTax == "" && total.BeforeTax == "" && len(reservation.RoomStays) == 1 {
			total = reservation.Global.Total
		}
		entry.TotalCents, entry.Currency = toCents(total), total.CurrencyCode
		translated = append(translated, entry)
	}
	return translated
}

// stayDates obtém check-in e check-out de um RoomStay. Se a mensagem trouxer
// TimeSpan, usa-o; senão deriva das diárias: check-in é a primeira
// EffectiveDate e check-out é o dia seguinte à última (inferência).
func stayDates(stay roomStay) (checkIn, checkOut kernel.Date, ok bool) {
	if start, errStart := kernel.ParseDate(stay.TimeSpan.Start); errStart == nil {
		if end, errEnd := kernel.ParseDate(stay.TimeSpan.End); errEnd == nil && end.After(start) {
			return start, end, true
		}
	}
	var first, last kernel.Date
	for _, rate := range stay.RoomRates {
		date, err := kernel.ParseDate(rate.EffectiveDate)
		if err != nil {
			continue
		}
		if first.IsZero() || date.Before(first) {
			first = date
		}
		if last.IsZero() || date.After(last) {
			last = date
		}
	}
	if first.IsZero() {
		return kernel.Date{}, kernel.Date{}, false
	}
	return first, last.AddDays(1), true
}

// toCents converte o valor da mensagem para centavos. A API manda o número
// SEM separador decimal e informa as casas em DecimalPlaces (13350 com 2
// casas = 133,50).
func toCents(value amount) int64 {
	raw := value.AfterTax
	if raw == "" {
		raw = value.BeforeTax
	}
	var number int64
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0
		}
		number = number*10 + int64(r-'0')
	}
	places := 2
	if value.DecimalPlaces != nil {
		places = *value.DecimalPlaces
	}
	for ; places < 2; places++ {
		number *= 10
	}
	for ; places > 2; places-- {
		number /= 10
	}
	return number
}

type acknowledgement struct {
	XMLName   xml.Name
	Namespace string   `xml:"xmlns,attr"`
	Version   string   `xml:"Version,attr"`
	TimeStamp string   `xml:"TimeStamp,attr"`
	Success   struct{} `xml:"Success"`
	New       *ackList `xml:"HotelReservations,omitempty"`
	Modified  *ackList `xml:"HotelResModifies,omitempty"`
}

type ackList struct {
	New      []ackItem `xml:"HotelReservation,omitempty"`
	Modified []ackItem `xml:"HotelResModify,omitempty"`
}

type ackItem struct {
	ID struct {
		Value  string `xml:"ResID_Value,attr"`
		Type   string `xml:"ResID_Type,attr"`
		Source string `xml:"ResID_Source,attr"`
	} `xml:"ResGlobalInfo>HotelReservationIDs>HotelReservationID"`
}

// Acknowledge confirma o recebimento das reservas. Sem a confirmação em até
// 30 minutos, a Booking.com passa a avisar o hotel por e-mail (fallback).
func (c *Client) Acknowledge(ctx context.Context, connection domain.Connection, reservations []domain.ExternalReservation) error {
	_, secure, _ := endpoints(connection)
	seen := make(map[string]bool)
	var newIDs, modifiedIDs []ackItem
	for _, reservation := range reservations {
		key := reservation.Kind + ":" + reservation.SourceID
		if reservation.SourceID == "" || seen[key] {
			continue
		}
		seen[key] = true
		item := ackItem{}
		item.ID.Value, item.ID.Type, item.ID.Source = reservation.SourceID, "14", "BOOKING.COM"
		if reservation.Kind == domain.ExternalNew {
			newIDs = append(newIDs, item)
		} else {
			modifiedIDs = append(modifiedIDs, item)
		}
	}

	if len(newIDs) > 0 {
		message := acknowledgement{XMLName: xml.Name{Local: "OTA_HotelResNotifRS"}, Namespace: otaNamespace,
			Version: "2.001", TimeStamp: timestamp(), New: &ackList{New: newIDs}}
		if err := c.postXML(ctx, connection, secure+"/hotels/ota/OTA_HotelResNotif", message); err != nil {
			return err
		}
	}
	if len(modifiedIDs) > 0 {
		message := acknowledgement{XMLName: xml.Name{Local: "OTA_HotelResModifyNotifRS"}, Namespace: otaNamespace,
			Version: "2.001", TimeStamp: timestamp(), Modified: &ackList{Modified: modifiedIDs}}
		if err := c.postXML(ctx, connection, secure+"/hotels/ota/OTA_HotelResModifyNotif", message); err != nil {
			return err
		}
	}
	return nil
}

func timestamp() string { return time.Now().UTC().Format("2006-01-02T15:04:05") }
