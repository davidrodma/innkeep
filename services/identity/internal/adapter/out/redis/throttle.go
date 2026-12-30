// Package redis contém os adaptadores de saída do identity para o Redis.
package redis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// LoginThrottle implementa app.LoginThrottle: conta tentativas de login
// malsucedidas e bloqueia temporariamente após o limite.
//
// É um caso de uso clássico de Redis: um contador com prazo de validade.
// INCR é atômico e o TTL faz a chave sumir sozinha — não existe tarefa de
// limpeza, e o estado é compartilhado por todas as réplicas do serviço.
type LoginThrottle struct {
	client      *goredis.Client
	maxFailures int64
	window      time.Duration
}

// NewLoginThrottle cria o controle (padrão: 5 falhas em 15 minutos).
func NewLoginThrottle(client *goredis.Client) *LoginThrottle {
	return &LoginThrottle{client: client, maxFailures: 5, window: 15 * time.Minute}
}

// key usa o hash do e-mail: evita guardar dado pessoal como chave do Redis.
func (t *LoginThrottle) key(identifier string) string {
	sum := sha256.Sum256([]byte(identifier))
	return "identity:login-failures:" + hex.EncodeToString(sum[:16])
}

// Blocked informa se o identificador está bloqueado e por quanto tempo.
func (t *LoginThrottle) Blocked(ctx context.Context, identifier string) (bool, time.Duration, error) {
	key := t.key(identifier)
	failures, err := t.client.Get(ctx, key).Int64()
	if errors.Is(err, goredis.Nil) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	if failures < t.maxFailures {
		return false, 0, nil
	}
	// Já está bloqueado; falta só saber por quanto tempo. Se o TTL não vier
	// (falha de rede ou chave sem prazo), informamos a janela inteira: o
	// bloqueio continua valendo e a falha não precisa virar erro.
	if ttl, err := t.client.TTL(ctx, key).Result(); err == nil && ttl > 0 {
		return true, ttl, nil
	}
	return true, t.window, nil
}

// RegisterFailure conta mais uma tentativa malsucedida.
func (t *LoginThrottle) RegisterFailure(ctx context.Context, identifier string) error {
	key := t.key(identifier)
	// Pipeline transacional (MULTI/EXEC): os dois comandos vão em uma única
	// ida ao Redis. ExpireNX só define o prazo se a chave ainda não tiver um,
	// de modo que a janela NÃO se renova a cada nova tentativa.
	pipe := t.client.TxPipeline()
	pipe.Incr(ctx, key)
	pipe.ExpireNX(ctx, key, t.window)
	_, err := pipe.Exec(ctx)
	return err
}

// Reset zera o contador após um login bem-sucedido.
func (t *LoginThrottle) Reset(ctx context.Context, identifier string) error {
	return t.client.Del(ctx, t.key(identifier)).Err()
}
