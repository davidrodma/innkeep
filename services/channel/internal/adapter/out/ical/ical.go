// Package ical é o adaptador de sincronização por calendários iCalendar
// (RFC 5545), o formato dos arquivos .ics.
//
// É a integração que funciona HOJE com qualquer conta do Airbnb e da
// Booking.com, sem contrato de parceria:
//
//   - EXPORTAÇÃO: o InnKeep publica uma URL com as datas esgotadas de cada
//     tipo de quarto; o canal importa essa URL e bloqueia as datas no anúncio.
//   - IMPORTAÇÃO: o canal publica uma URL com as reservas do anúncio; o
//     InnKeep a lê periodicamente e cria as reservas correspondentes.
//
// Limitações inerentes ao formato (não a esta implementação):
//   - não é em tempo real — é o canal quem decide de quanto em quanto tempo
//     relê o nosso calendário (de minutos a algumas horas), então existe uma
//     janela em que um overbooking é possível;
//   - o calendário não traz preço nem os dados do hóspede.
package ical

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/davidrodma/innkeep/pkg/contracts"
	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/services/channel/internal/domain"
)

const maxCalendarSize = 2 << 20 // 2 MiB

// Connector implementa app.Connector para conexões em modo iCal.
type Connector struct {
	http *http.Client
}

// New cria o adaptador.
func New(httpClient *http.Client) *Connector { return &Connector{http: httpClient} }

// PushAvailability não faz nada: no iCal é o canal que vem buscar o nosso
// calendário (veja Encode e o endpoint público do serviço).
func (c *Connector) PushAvailability(context.Context, domain.Connection, domain.Mapping, []domain.DayAvailability) error {
	return nil
}

// PushRates não faz nada: o formato iCal não transporta preços.
func (c *Connector) PushRates(context.Context, domain.Connection, domain.Mapping, string, []domain.DayRate) error {
	return nil
}

// Acknowledge não faz nada: um calendário não tem fila de mensagens.
func (c *Connector) Acknowledge(context.Context, domain.Connection, []domain.ExternalReservation) error {
	return nil
}

// Pull lê o calendário de cada mapeamento e devolve o RETRATO COMPLETO das
// reservas do canal. Se qualquer calendário falhar, a rodada inteira é
// abortada: um retrato parcial faria reservas parecerem canceladas.
func (c *Connector) Pull(ctx context.Context, connection domain.Connection, mappings []domain.Mapping) (domain.PullResult, error) {
	result := domain.PullResult{Snapshot: true}
	// "Hoje" é lido uma vez por rodada e passado adiante: assim skip não
	// depende do relógio e pode ser testada com datas fixas.
	today := kernel.Today(time.UTC)
	for _, mapping := range mappings {
		if mapping.ICalImportURL == "" {
			continue
		}
		events, err := c.fetch(ctx, mapping.ICalImportURL)
		if err != nil {
			return domain.PullResult{}, fmt.Errorf("ical: lendo o calendário do canal: %w", err)
		}
		for _, event := range events {
			if skip(connection.Channel, event, today) {
				continue
			}
			result.Reservations = append(result.Reservations, domain.ExternalReservation{
				// O UID do evento identifica a reserva. O ID do mapeamento
				// entra na chave porque UIDs só são únicos dentro de um arquivo.
				ExternalID: mapping.ID[:8] + ":" + event.UID,
				Kind:       domain.ExternalNew, MappingID: mapping.ID,
				CheckIn: event.Start, CheckOut: event.End, Adults: 1,
				HolderName: "", PaymentCollect: contracts.CollectChannel,
				Notes: strings.TrimSpace(event.Summary + " " + event.Description),
			})
		}
	}
	return result, nil
}

// skip decide se um evento do calendário NÃO é uma reserva.
//
// O Airbnb exporta, além das reservas ("Reserved"), os dias bloqueados
// ("Airbnb (Not available)") — inclusive bloqueios que ele mesmo criou ao
// importar o NOSSO calendário. Importá-los de volta criaria um eco infinito.
// Já a Booking.com rotula tudo como "CLOSED - Not available", reserva ou não,
// então lá não há como filtrar.
//
// Recebe "today" como parâmetro em vez de consultar o relógio: com datas
// fixas, um teste que passa hoje não pode começar a falhar no mês que vem.
func skip(channel domain.Channel, event Event, today kernel.Date) bool {
	if event.End.Before(today) {
		return true // estadia já encerrada
	}
	summary := strings.ToLower(event.Summary)
	return channel == domain.ChannelAirbnb && strings.Contains(summary, "not available")
}

func (c *Connector) fetch(ctx context.Context, url string) ([]Event, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "InnKeep-ChannelManager/1.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCalendarSize))
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

// Event é um VEVENT com data de início (inclusive) e fim (exclusive).
type Event struct {
	UID         string
	Start       kernel.Date
	End         kernel.Date
	Summary     string
	Description string
}

// Parse extrai os eventos de um arquivo iCalendar.
//
// Particularidades do formato tratadas aqui:
//   - "desdobramento" de linhas: uma linha longa continua na seguinte, que
//     começa com espaço ou TAB;
//   - a propriedade pode ter parâmetros antes dos dois-pontos
//     (DTSTART;VALUE=DATE:20261224);
//   - datas podem vir só como data (AAAAMMDD) ou com hora (AAAAMMDDTHHMMSSZ).
func Parse(data []byte) ([]Event, error) {
	if !bytes.Contains(data, []byte("BEGIN:VCALENDAR")) {
		return nil, fmt.Errorf("o conteúdo não é um calendário iCalendar")
	}

	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if len(lines) > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			lines[len(lines)-1] += line[1:]
			continue
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	var (
		events  []Event
		current *Event
	)
	for _, line := range lines {
		name, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		name, _, _ = strings.Cut(name, ";") // descarta parâmetros
		switch strings.ToUpper(name) {
		case "BEGIN":
			if strings.EqualFold(value, "VEVENT") {
				current = &Event{}
			}
		case "END":
			if strings.EqualFold(value, "VEVENT") && current != nil {
				if current.End.IsZero() && !current.Start.IsZero() {
					current.End = current.Start.AddDays(1)
				}
				if current.UID != "" && !current.Start.IsZero() && current.End.After(current.Start) {
					events = append(events, *current)
				}
				current = nil
			}
		case "UID":
			if current != nil {
				current.UID = strings.TrimSpace(value)
			}
		case "DTSTART":
			if current != nil {
				current.Start = parseDate(value)
			}
		case "DTEND":
			if current != nil {
				current.End = parseDate(value)
			}
		case "SUMMARY":
			if current != nil {
				current.Summary = unescape(value)
			}
		case "DESCRIPTION":
			if current != nil {
				current.Description = unescape(value)
			}
		}
	}
	return events, nil
}

func parseDate(value string) kernel.Date {
	value = strings.TrimSpace(value)
	if len(value) < 8 {
		return kernel.Date{}
	}
	parsed, err := time.Parse("20060102", value[:8])
	if err != nil {
		return kernel.Date{}
	}
	return kernel.DateOf(parsed)
}

func unescape(value string) string {
	return strings.NewReplacer(`\n`, " ", `\N`, " ", `\,`, ",", `\;`, ";", `\\`, `\`).Replace(value)
}

// Range é um período ocupado [From, To).
type Range struct {
	From kernel.Date
	To   kernel.Date
}

// Encode gera o calendário exportado com os períodos esgotados.
//
// DTEND é exclusivo no iCalendar para eventos de dia inteiro — a mesma
// convenção de intervalo semiaberto que o InnKeep usa internamente, então
// aqui não há conversão a fazer.
func Encode(calendarName, uidScope string, ranges []Range) []byte {
	var buffer bytes.Buffer
	line := func(text string) { buffer.WriteString(text + "\r\n") } // o padrão exige CRLF
	stamp := time.Now().UTC().Format("20060102T150405Z")

	line("BEGIN:VCALENDAR")
	line("VERSION:2.0")
	line("PRODID:-//InnKeep//Channel Manager//PT-BR")
	line("CALSCALE:GREGORIAN")
	line("METHOD:PUBLISH")
	line("X-WR-CALNAME:" + escape(calendarName))
	for _, period := range ranges {
		line("BEGIN:VEVENT")
		// UID estável: o mesmo período gera sempre o mesmo identificador, e o
		// canal reconhece que é o mesmo evento a cada releitura.
		line(fmt.Sprintf("UID:%s-%s-%s@innkeep", uidScope, compact(period.From), compact(period.To)))
		line("DTSTAMP:" + stamp)
		line("DTSTART;VALUE=DATE:" + compact(period.From))
		line("DTEND;VALUE=DATE:" + compact(period.To))
		line("SUMMARY:Indisponível (InnKeep)")
		line("TRANSP:OPAQUE")
		line("END:VEVENT")
	}
	line("END:VCALENDAR")
	return buffer.Bytes()
}

func compact(date kernel.Date) string { return strings.ReplaceAll(date.String(), "-", "") }

func escape(value string) string {
	return strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\n", `\n`, "\r", "").Replace(value)
}
