// Package safehttp fornece o cliente HTTP usado para falar com endereços
// informados por usuários (URL da API do canal, URL do calendário iCal).
//
// O risco aqui é SSRF (Server-Side Request Forgery): se o servidor busca
// qualquer URL que alguém cadastre, essa pessoa pode apontá-lo para dentro da
// nossa rede — o endpoint de metadados da nuvem (169.254.169.254, que entrega
// credenciais da AWS), o banco, outros serviços internos. A defesa é recusar,
// NO MOMENTO DA CONEXÃO, qualquer destino em faixa de IP privada.
package safehttp

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"
)

// ErrForbiddenAddress indica uma tentativa de conexão a um endereço interno.
var ErrForbiddenAddress = errors.New("safehttp: destino em rede interna não permitido")

// New cria o cliente. Com allowPrivate=true as verificações são desligadas —
// necessário em desenvolvimento, onde o simulador de OTA roda na rede do
// Docker; em produção deve ficar false.
func New(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		// Control roda depois da resolução de DNS e antes do connect(): ele
		// enxerga o IP REAL do destino. Validar só o nome do host não basta —
		// um domínio pode resolver para um IP público na checagem e para um
		// IP interno na conexão ("DNS rebinding").
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || !isPublic(ip) {
				return fmt.Errorf("%w: %s", ErrForbiddenAddress, host)
			}
			return nil
		}
	}
	return &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 45 * time.Second,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       60 * time.Second,
		},
		// Redirecionamentos também passam pelo Control acima; aqui apenas
		// limitamos a quantidade.
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("safehttp: redirecionamentos demais")
			}
			return nil
		},
	}
}

// isPublic diz se o IP pode ser acessado. Bloqueia loopback, redes privadas,
// link-local (inclusive 169.254.169.254, o endereço de metadados da nuvem,
// alvo clássico de SSRF), multicast e o endereço "não especificado" (0.0.0.0).
func isPublic(ip net.IP) bool {
	blocked := ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast()
	return !blocked
}
