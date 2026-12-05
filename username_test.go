package whatsmeow

import (
	"errors"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestValidateUsername(t *testing.T) {
	cases := map[string]error{
		"good.name_1":   nil,
		"ab":            UsernameInvalidLength,
		"has space":     UsernameInvalidCharacter,
		"12345":         UsernameInvalidNoLetters,
		".start":        UsernameInvalidPeriods,
		"two..dots":     UsernameInvalidPeriods,
		"www.example":   UsernameInvalidWWWPrefix,
		"example.com":   UsernameInvalidDomainSuffix,
		"my_whatsapp":   UsernameInvalidWord,
		"Mixed.Case_ok": nil,
	}
	for name, want := range cases {
		if got := ValidateUsername(name, 3, 35); !errors.Is(got, want) && got != want {
			t.Errorf("ValidateUsername(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestUsernameErrorCode(t *testing.T) {
	err := errors.Join(errors.New("graphql error"), types.GraphQLErrors{{Extensions: types.GraphQLErrorExtensions{ErrorCode: UsernameErrChangeBlocked}}})
	if code := UsernameErrorCode(err); code != UsernameErrChangeBlocked {
		t.Fatalf("got %d", code)
	}
	if code := UsernameErrorCode(&IQError{Code: 404}); code != 404 {
		t.Fatalf("got %d", code)
	}
}

func TestParseUsernameLID(t *testing.T) {
	if got := parseUsernameLID("123"); got != types.NewJID("123", types.HiddenUserServer) {
		t.Fatalf("bare: %v", got)
	}
	if got := parseUsernameLID("123@lid"); got != types.NewJID("123", types.HiddenUserServer) {
		t.Fatalf("full: %v", got)
	}
}
