// Package argon2id implementa a porta app.PasswordHasher com o algoritmo
// Argon2id, o vencedor da Password Hashing Competition e a recomendação
// atual da OWASP para armazenar senhas.
//
// Por que não SHA-256? Hashes "rápidos" permitem testar bilhões de senhas por
// segundo em GPUs. O Argon2id é deliberadamente lento e exige muita MEMÓRIA
// para cada tentativa, o que torna a força bruta em massa economicamente
// inviável mesmo com hardware especializado.
package argon2id

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Parâmetros recomendados pela OWASP (Password Storage Cheat Sheet):
// 19 MiB de memória, 2 iterações, 1 thread.
const (
	memoryKiB   = 19 * 1024
	iterations  = 2
	parallelism = 1
	saltLength  = 16
	keyLength   = 32
)

// Hasher gera e confere hashes Argon2id.
type Hasher struct{}

// New cria o hasher.
func New() Hasher { return Hasher{} }

// Hash devolve o hash no formato PHC, que embute algoritmo, parâmetros e sal:
//
//	$argon2id$v=19$m=19456,t=2,p=1$<sal>$<hash>
//
// Como os parâmetros viajam junto, dá para endurecê-los no futuro sem
// invalidar os hashes já gravados.
func (Hasher) Hash(password string) (string, error) {
	salt := make([]byte, saltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("argon2id: gerando sal: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, iterations, memoryKiB, parallelism, keyLength)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, memoryKiB, iterations, parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// Verify confere a senha contra um hash PHC.
func (Hasher) Verify(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, errors.New("argon2id: formato de hash desconhecido")
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, errors.New("argon2id: versão incompatível")
	}
	var (
		memory  uint32
		time    uint32
		threads uint8
	)
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &time, &threads); err != nil {
		return false, errors.New("argon2id: parâmetros inválidos")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, errors.New("argon2id: sal inválido")
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, errors.New("argon2id: hash inválido")
	}

	actual := argon2.IDKey([]byte(password), salt, time, memory, threads, uint32(len(expected)))
	// Comparação em tempo constante: não revela, pelo tempo de resposta,
	// quantos bytes iniciais estavam corretos.
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}
