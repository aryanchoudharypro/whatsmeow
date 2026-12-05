// Copyright (c) 2026 Tulir Asokan
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package whatsmeow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// MEX document IDs of WA Web's username operations
// (WAWebMexGetUsernameJobQuery, WAWebMexSetUsernameJobMutation,
// WAWebMexSetUsernameKeyJobMutation, WAWebMexUsernameAvailabilityQuery).
const (
	queryGetUsername          = "25347099718279209"
	mutationSetUsername       = "25757341163897635"
	mutationSetUsernameKey    = "9749436995157074"
	queryUsernameAvailability = "26122779627399568"
)

// Status codes the username operations answer with (WAWebUsernameErrorUtils).
const (
	UsernameErrNotAvailable            = 40601
	UsernameErrSetOverLimit            = 40602
	UsernameErrChangeBlocked           = 40603
	UsernameErrKeyRequestorRateLimited = 42901
	UsernameErrKeyRequesteeRateLimited = 42902
)

// UsernameState is the state of this account's own username.
type UsernameState string

const (
	UsernameStateActive   UsernameState = "ACTIVE"
	UsernameStateReserved UsernameState = "RESERVED"
)

// OwnUsername is this account's username, its state and its username key.
type OwnUsername struct {
	Username string
	State    UsernameState
	// Key is the username key (WA's "pin") people need to find this account by
	// its username. Empty when no key is set.
	Key string
}

// UsernameErrorCode returns the status code a username operation failed with
// (one of the UsernameErr* constants, or an HTTP-like code such as 404 or
// 429), or 0 if err carries none.
func UsernameErrorCode(err error) int {
	var gqlErr types.GraphQLError
	if errors.As(err, &gqlErr) {
		return gqlErr.Extensions.ErrorCode
	}
	var iqErr *IQError
	if errors.As(err, &iqErr) {
		return iqErr.Code
	}
	return 0
}

// StripUsernameAt removes the "@" that is only shown in front of a username:
// WA Web never sends it (WAWebUsernameTypes.asUsername).
func StripUsernameAt(username string) string {
	return strings.TrimPrefix(strings.TrimSpace(username), "@")
}

// UsernameValidationError says why a username can't be used, as WA Web's
// WAWebUsernameValidationUtils.validateUsernameLocally checks before asking
// the server.
type UsernameValidationError string

const (
	UsernameInvalidCharacter    UsernameValidationError = "INVALID_CHARACTER"
	UsernameInvalidLength       UsernameValidationError = "INVALID_LENGTH"
	UsernameInvalidNoLetters    UsernameValidationError = "INVALID_NO_LETTERS"
	UsernameInvalidPeriods      UsernameValidationError = "INVALID_PERIODS"
	UsernameInvalidDomainSuffix UsernameValidationError = "INVALID_DOMAIN_SUFFIX"
	UsernameInvalidWWWPrefix    UsernameValidationError = "INVALID_WWW_PREFIX"
	UsernameInvalidWord         UsernameValidationError = "INVALID_WORD"
)

func (e UsernameValidationError) Error() string { return "invalid username: " + string(e) }

var usernameDomainSuffixes = []string{".com", ".org", ".net", ".int", ".edu", ".gov", ".mil", ".arpa", ".html", ".htm", ".txt", ".xml"}
var usernameReservedWords = []string{"whatsapp", "instagram", "facebook", "oculus"}

// ValidateUsername checks a username the way WA Web does before it sends one.
// minLen and maxLen are the username_min_length and username_max_length
// server flags (3 and 35 by default). It returns nil or a
// UsernameValidationError.
func ValidateUsername(username string, minLen, maxLen int) error {
	hasLetter := false
	for _, r := range username {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			hasLetter = true
		case r >= '0' && r <= '9', r == '_', r == '.':
		default:
			return UsernameInvalidCharacter
		}
	}
	if len(username) < minLen || len(username) > maxLen {
		return UsernameInvalidLength
	}
	if !hasLetter {
		return UsernameInvalidNoLetters
	}
	if strings.HasPrefix(username, ".") || strings.HasSuffix(username, ".") || strings.Contains(username, "..") {
		return UsernameInvalidPeriods
	}
	lower := strings.ToLower(username)
	if strings.HasPrefix(lower, "www.") {
		return UsernameInvalidWWWPrefix
	}
	for _, suffix := range usernameDomainSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return UsernameInvalidDomainSuffix
		}
	}
	for _, word := range usernameReservedWords {
		if strings.Contains(lower, word) {
			return UsernameInvalidWord
		}
	}
	return nil
}

type respUsernameInfo struct {
	Username *string `json:"username"`
	State    *string `json:"state"`
	Pin      *string `json:"pin"`
}

// GetOwnUsername fetches this account's username, its state and its key, as
// WA Web's WAWebGetUsernameQueryJob does. It returns nil without an error
// when the account has no username (the server answers 404).
func (cli *Client) GetOwnUsername(ctx context.Context) (*OwnUsername, error) {
	data, err := cli.sendMexIQ(ctx, queryGetUsername, map[string]any{})
	if err != nil {
		if UsernameErrorCode(err) == 404 {
			return nil, nil
		}
		return nil, err
	}
	var resp struct {
		Get *struct {
			Info *respUsernameInfo `json:"username_info"`
		} `json:"xwa2_username_get"`
	}
	if err = json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse username response: %w", err)
	}
	if resp.Get == nil || resp.Get.Info == nil {
		return nil, nil
	}
	own := &OwnUsername{}
	if resp.Get.Info.Username != nil {
		own.Username = StripUsernameAt(*resp.Get.Info.Username)
	}
	if resp.Get.Info.State != nil {
		own.State = UsernameState(*resp.Get.Info.State)
	}
	if resp.Get.Info.Pin != nil {
		own.Key = *resp.Get.Info.Pin
	}
	if own.Username == "" && own.State == "" {
		return nil, nil
	}
	return own, nil
}

// SetUsername sets, changes or (with an empty username) deletes this
// account's username, as WA Web's WAWebSetUsernameJob does. reserved must be
// true while the current username is only reserved. sessionID is a random
// ID shared by the availability checks and the save of one editing session.
func (cli *Client) SetUsername(ctx context.Context, username string, reserved bool, sessionID string) error {
	username = StripUsernameAt(username)
	vars := map[string]any{}
	if username != "" {
		vars = map[string]any{
			"input":      username,
			"reserved":   reserved,
			"session_id": sessionID,
			"source":     "USER_INPUT",
		}
	}
	data, err := cli.sendMexIQ(ctx, mutationSetUsername, vars)
	if err != nil {
		return err
	}
	var resp struct {
		Set *struct {
			Result string `json:"result"`
		} `json:"xwa2_username_set"`
	}
	if err = json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("failed to parse set username response: %w", err)
	}
	if resp.Set == nil || resp.Set.Result != "SUCCESS" {
		result := ""
		if resp.Set != nil {
			result = resp.Set.Result
		}
		return fmt.Errorf("server didn't accept the username (result %q)", result)
	}
	return nil
}

// CheckUsernameAvailability asks whether a username is free, as WA Web's
// username field does while you type. The server may suggest other names.
func (cli *Client) CheckUsernameAvailability(ctx context.Context, username, sessionID string) (available bool, suggestions []string, err error) {
	data, err := cli.sendMexIQ(ctx, queryUsernameAvailability, map[string]any{
		"input":      StripUsernameAt(username),
		"session_id": sessionID,
		"source":     "USER_INPUT",
	})
	if err != nil {
		return false, nil, err
	}
	var resp struct {
		Check *struct {
			Result      string   `json:"result"`
			Suggestions []string `json:"suggestions"`
		} `json:"xwa2_username_check"`
	}
	if err = json.Unmarshal(data, &resp); err != nil {
		return false, nil, fmt.Errorf("failed to parse username check response: %w", err)
	}
	if resp.Check == nil {
		return false, nil, nil
	}
	return resp.Check.Result == "SUCCESS", resp.Check.Suggestions, nil
}

// SetUsernameKey sets or (with an empty key) removes the username key people
// need to find this account by its username (WAWebMexSetUsernameKeyJob).
func (cli *Client) SetUsernameKey(ctx context.Context, key string) error {
	vars := map[string]any{}
	if key != "" {
		vars["pin"] = key
	}
	data, err := cli.sendMexIQ(ctx, mutationSetUsernameKey, vars)
	if err != nil {
		return err
	}
	var resp struct {
		Set *struct {
			Result string `json:"result"`
		} `json:"xwa2_username_pin_set"`
	}
	if err = json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("failed to parse set username key response: %w", err)
	}
	if resp.Set == nil || resp.Set.Result != "SUCCESS" {
		return fmt.Errorf("server didn't accept the username key")
	}
	return nil
}

// UsernameLookup is what the server said about a username.
type UsernameLookup struct {
	// Found is false when no account answers to the username (or it can't be
	// reached from here).
	Found bool
	// KeyRequired is true when the account exists but protects its username
	// with a key: look it up again with the key.
	KeyRequired bool
	// JID is the account (normally a LID) and PhoneNumber its number, when the
	// server disclosed one.
	JID         types.JID
	PhoneNumber types.JID
	// Username as the server spelled it back.
	Username     string
	IsBusiness   bool
	VerifiedName *types.VerifiedName
}

// LookupUsername finds the account behind a username, as WA Web's
// WAWebQueryExistsJob.queryUsernameExists does when you search for
// "@username" or "@username:key". key is the account's username key, or "".
// A LID-PN pair the server discloses is stored.
func (cli *Client) LookupUsername(ctx context.Context, username, key string) (*UsernameLookup, error) {
	username = StripUsernameAt(username)
	contactAttrs := waBinary.Attrs{"username": username}
	if key != "" {
		contactAttrs["pin"] = key
	}
	resp, err := cli.sendIQ(ctx, infoQuery{
		Namespace: "usync",
		Type:      iqGet,
		To:        types.ServerJID,
		Content: []waBinary.Node{{
			Tag: "usync",
			Attrs: waBinary.Attrs{
				"sid":     cli.generateRequestID(),
				"mode":    "query",
				"last":    "true",
				"index":   "0",
				"context": "interactive",
			},
			Content: []waBinary.Node{
				{Tag: "query", Content: []waBinary.Node{
					{Tag: "contact", Attrs: waBinary.Attrs{"addressing_mode": "lid"}},
					{Tag: "business", Content: []waBinary.Node{{Tag: "verified_name"}}},
				}},
				{Tag: "list", Content: []waBinary.Node{{
					Tag:     "user",
					Content: []waBinary.Node{{Tag: "contact", Attrs: contactAttrs}},
				}}},
			},
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to send username lookup: %w", err)
	}
	list, ok := resp.GetOptionalChildByTag("usync", "list")
	if !ok {
		return nil, &ElementMissingError{Tag: "list", In: "response to username lookup"}
	}
	users := list.GetChildrenByTag("user")
	if len(users) != 1 {
		return &UsernameLookup{}, nil
	}
	user := users[0]
	contact, ok := user.GetOptionalChildByTag("contact")
	if !ok {
		return nil, &ElementMissingError{Tag: "contact", In: "response to username lookup"}
	}
	if errNode, hasErr := contact.GetOptionalChildByTag("error"); hasErr {
		eag := errNode.AttrGetter()
		return nil, &IQError{Code: eag.OptionalInt("code"), Text: eag.OptionalString("text"), ErrorNode: &errNode, RawNode: resp}
	}
	cag := contact.AttrGetter()
	if cag.OptionalString("type") == "out" {
		return &UsernameLookup{}, nil
	}
	out := &UsernameLookup{Username: StripUsernameAt(cag.OptionalString("username"))}
	out.JID = user.AttrGetter().OptionalJIDOrEmpty("jid").ToNonAD()
	if out.JID.IsEmpty() {
		out.KeyRequired = true
		return out, nil
	}
	out.Found = true
	if business, isBiz := user.GetOptionalChildByTag("business"); isBiz {
		if _, hasErr := business.GetOptionalChildByTag("error"); !hasErr {
			out.IsBusiness = true
			out.PhoneNumber = business.AttrGetter().OptionalJIDOrEmpty("pn_jid").ToNonAD()
			out.VerifiedName, err = parseVerifiedName(business)
			if err != nil {
				cli.Log.Warnf("Failed to parse verified name of username lookup result: %v", err)
			}
		}
	}
	if out.JID.Server == types.HiddenUserServer && out.PhoneNumber.Server == types.DefaultUserServer {
		if err = cli.Store.LIDs.PutManyLIDMappings(ctx, []store.LIDMapping{{LID: out.JID, PN: out.PhoneNumber}}); err != nil {
			cli.Log.Warnf("Failed to store LID mapping from username lookup: %v", err)
		}
	}
	return out, nil
}

// UserUsername is a user's username as the server reported it.
type UserUsername struct {
	Username string
	// Present is true when the server answered for this user: an empty
	// Username then means the user has no username (any one known before was
	// deleted).
	Present bool
}

// GetUsernames asks the server for users' usernames with the usync username
// protocol, as WA Web's WAWebQueryExistsJob.queryWidUsernameExists does.
func (cli *Client) GetUsernames(ctx context.Context, jids []types.JID) (map[types.JID]UserUsername, error) {
	list, err := cli.usync(ctx, jids, "query", "interactive", []waBinary.Node{{Tag: "username"}})
	if err != nil {
		return nil, err
	}
	out := make(map[types.JID]UserUsername, len(jids))
	for _, child := range list.GetChildren() {
		jid, ok := child.Attrs["jid"].(types.JID)
		if child.Tag != "user" || !ok {
			continue
		}
		node, ok := child.GetOptionalChildByTag("username")
		if !ok {
			continue
		}
		if _, hasErr := node.GetOptionalChildByTag("error"); hasErr {
			continue
		}
		content, _ := node.Content.([]byte)
		out[jid.ToNonAD()] = UserUsername{Username: StripUsernameAt(string(content)), Present: true}
	}
	return out, nil
}
