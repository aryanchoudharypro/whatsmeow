// Copyright (c) 2022 Tulir Asokan
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package types

import (
	"time"

	"go.mau.fi/util/exslices"
	"go.mau.fi/util/jsontime"

	"go.mau.fi/whatsmeow/proto/waVnameCert"
)

// VerifiedName contains verified WhatsApp business details.
type VerifiedName struct {
	Certificate *waVnameCert.VerifiedNameCertificate
	Details     *waVnameCert.VerifiedNameCertificate_Details

	VerifiedLevel string
	Version       int
	HostStorage   int
	ActualActors  int
	PrivacyModeTS time.Time
}

// UserInfo contains info about a WhatsApp user.
type UserInfo struct {
	VerifiedName *VerifiedName
	Status       string
	PictureID    string
	Devices      []JID
	LID          JID
}

type BotListInfo struct {
	BotJID    JID
	PersonaID string
}

type BotProfileInfo struct {
	JID                 JID
	Name                string
	Attributes          string
	Description         string
	Category            string
	IsDefault           bool
	Prompts             []string
	PersonaID           string
	Commands            []BotProfileCommand
	CommandsDescription string
}

type BotProfileCommand struct {
	Name        string
	Description string
}

// ProfilePictureInfo contains the ID and URL for a WhatsApp user's profile picture or group's photo.
type ProfilePictureInfo struct {
	URL  string `json:"url"`  // The full URL for the image, can be downloaded with a simple HTTP request.
	ID   string `json:"id"`   // The ID of the image. This is the same as UserInfo.PictureID.
	Type string `json:"type"` // The type of image. Known types include "image" (full res) and "preview" (thumbnail).

	DirectPath string `json:"direct_path"` // The path to the image, probably not very useful

	Hash []byte `json:"hash"` // Some kind of hash (format is unknown)
}

// ContactInfo contains the cached names of a WhatsApp user.
type ContactInfo struct {
	Found bool

	FirstName    string
	FullName     string
	PushName     string
	BusinessName string
	// Only for LID members encountered in groups, the phone number in the form "+1∙∙∙∙∙∙∙∙80"
	RedactedPhone string
}

// LocalChatSettings contains the cached local settings for a chat.
type LocalChatSettings struct {
	Found bool

	MutedUntil time.Time
	Pinned     bool
	Archived   bool
}

// IsOnWhatsAppResponse contains information received in response to checking if a phone number is on WhatsApp.
type IsOnWhatsAppResponse struct {
	Query string // The query string used
	JID   JID    // The canonical user ID
	IsIn  bool   // Whether the phone is registered or not.

	PhoneNumber JID

	VerifiedName *VerifiedName // If the phone is a business, the verified business details.
}

// BusinessMessageLinkTarget contains the info that is found using a business message link (see Client.ResolveBusinessMessageLink)
type BusinessMessageLinkTarget struct {
	JID JID // The JID of the business.

	PushName      string // The notify / push name of the business.
	VerifiedName  string // The verified business name.
	IsSigned      bool   // Some boolean, seems to be true?
	VerifiedLevel string // I guess the level of verification, starting from "unknown".

	Message string // The message that WhatsApp clients will pre-fill in the input box when clicking the link.
}

// ContactQRLinkTarget contains the info that is found using a contact QR link (see Client.ResolveContactQRLink)
type ContactQRLinkTarget struct {
	JID      JID    // The JID of the user.
	Type     string // Might always be "contact".
	PushName string // The notify / push name of the user.
}

// PrivacySetting is an individual setting value in the user's privacy settings.
type PrivacySetting string

// Possible privacy setting values.
const (
	PrivacySettingUndefined        PrivacySetting = ""
	PrivacySettingAll              PrivacySetting = "all"
	PrivacySettingContacts         PrivacySetting = "contacts"
	PrivacySettingContactAllowlist PrivacySetting = "contact_allowlist"
	PrivacySettingContactBlacklist PrivacySetting = "contact_blacklist"
	PrivacySettingMatchLastSeen    PrivacySetting = "match_last_seen"
	PrivacySettingKnown            PrivacySetting = "known"
	PrivacySettingNone             PrivacySetting = "none"
	PrivacySettingOnStandard       PrivacySetting = "on_standard"
	PrivacySettingOff              PrivacySetting = "off"
)

// PrivacySettingType is the type of privacy setting.
type PrivacySettingType string

const (
	PrivacySettingTypeGroupAdd     PrivacySettingType = "groupadd"     // Valid values: PrivacySettingAll, PrivacySettingContacts, PrivacySettingContactBlacklist, PrivacySettingNone
	PrivacySettingTypeLastSeen     PrivacySettingType = "last"         // Valid values: PrivacySettingAll, PrivacySettingContacts, PrivacySettingContactBlacklist, PrivacySettingNone
	PrivacySettingTypeStatus       PrivacySettingType = "status"       // Valid values: PrivacySettingAll, PrivacySettingContacts, PrivacySettingContactBlacklist, PrivacySettingNone
	PrivacySettingTypeProfile      PrivacySettingType = "profile"      // Valid values: PrivacySettingAll, PrivacySettingContacts, PrivacySettingContactBlacklist, PrivacySettingNone
	PrivacySettingTypeReadReceipts PrivacySettingType = "readreceipts" // Valid values: PrivacySettingAll, PrivacySettingNone
	PrivacySettingTypeOnline       PrivacySettingType = "online"       // Valid values: PrivacySettingAll, PrivacySettingMatchLastSeen
	PrivacySettingTypeCallAdd      PrivacySettingType = "calladd"      // Valid values: PrivacySettingAll, PrivacySettingKnown
	PrivacySettingTypeMessages     PrivacySettingType = "messages"     // Valid values: PrivacySettingAll, PrivacySettingContacts
	PrivacySettingTypeDefense      PrivacySettingType = "defense"      // Valid values: PrivacySettingOnStandard, PrivacySettingOff
	PrivacySettingTypeStickers     PrivacySettingType = "stickers"     // Valid values: PrivacySettingContacts, PrivacySettingContactAllowlist, PrivacySettingNone
)

// PrivacySettings contains the user's privacy settings.
type PrivacySettings struct {
	GroupAdd     PrivacySetting // Valid values: PrivacySettingAll, PrivacySettingContacts, PrivacySettingContactBlacklist, PrivacySettingNone
	LastSeen     PrivacySetting // Valid values: PrivacySettingAll, PrivacySettingContacts, PrivacySettingContactBlacklist, PrivacySettingNone
	Status       PrivacySetting // Valid values: PrivacySettingAll, PrivacySettingContacts, PrivacySettingContactBlacklist, PrivacySettingNone
	Profile      PrivacySetting // Valid values: PrivacySettingAll, PrivacySettingContacts, PrivacySettingContactBlacklist, PrivacySettingNone
	ReadReceipts PrivacySetting // Valid values: PrivacySettingAll, PrivacySettingNone
	CallAdd      PrivacySetting // Valid values: PrivacySettingAll, PrivacySettingKnown
	Online       PrivacySetting // Valid values: PrivacySettingAll, PrivacySettingMatchLastSeen
	Messages     PrivacySetting // Valid values: PrivacySettingAll, PrivacySettingContacts
	Defense      PrivacySetting // Valid values: PrivacySettingOnStandard, PrivacySettingOff
	Stickers     PrivacySetting // Valid values: PrivacySettingContacts, PrivacySettingContactAllowlist, PrivacySettingNone
}

// PrivacyDisallowedList is who a "My contacts except..." privacy setting
// (PrivacySettingContactBlacklist) leaves out.
type PrivacyDisallowedList struct {
	Name  PrivacySettingType
	DHash string
	Users []PrivacyListUser
}

// PrivacyListUser is one person in a PrivacyDisallowedList: usually their LID,
// with their phone number JID in PN when the server gives it.
type PrivacyListUser struct {
	JID JID
	PN  JID
}

// PrivacyListAction is whether a PrivacyListChange adds or removes someone.
type PrivacyListAction string

const (
	PrivacyListActionAdd    PrivacyListAction = "add"
	PrivacyListActionRemove PrivacyListAction = "remove"
)

// PrivacyListChange adds someone to or removes them from a disallowed list.
type PrivacyListChange struct {
	Action PrivacyListAction
	JID    JID // LID
	PN     JID // phone number JID, if known
}

// StatusPrivacyType is the type of list in StatusPrivacy.
type StatusPrivacyType string

const (
	// StatusPrivacyTypeContacts means statuses are sent to all contacts.
	StatusPrivacyTypeContacts StatusPrivacyType = "contacts"
	// StatusPrivacyTypeBlacklist means statuses are sent to all contacts, except the ones on the list.
	StatusPrivacyTypeBlacklist StatusPrivacyType = "blacklist"
	// StatusPrivacyTypeWhitelist means statuses are only sent to users on the list.
	StatusPrivacyTypeWhitelist StatusPrivacyType = "whitelist"
)

// StatusPrivacy contains the settings for who to send status messages to by default.
type StatusPrivacy struct {
	Type StatusPrivacyType
	List []JID

	IsDefault bool
}

type SetStatusEmoji struct {
	Content string `json:"content"`
}

type SetStatusInput struct {
	Text     *string          `json:"text"`
	Emoji    *SetStatusEmoji  `json:"emoji,omitempty"`
	Duration jsontime.Seconds `json:"ephemeral_duration_sec"`
}

// TextStatus is a user's About/status text, as returned by the newer
// xwa2_text_status_list mex query (the read-side counterpart of
// SetStatusMessage). The legacy usync <status/> node is no longer kept in
// sync with this once a client has updated the status via that mutation, so
// this is the only reliable way to read a fresh value.
type TextStatus struct {
	JID   JID             `json:"jid"`
	Text  string          `json:"text"`
	Emoji *SetStatusEmoji `json:"emoji"`
	// LastUpdateTime is a unix timestamp encoded as a JSON string by the server.
	LastUpdateTime       string `json:"last_update_time"`
	EphemeralDurationSec int    `json:"ephemeral_duration_sec"`
}

// Blocklist contains the user's current list of blocked users.
type Blocklist struct {
	AddressingMode AddressingMode

	DHash string // TODO is this just a timestamp?
	JIDs  []JID
	// Entries has the same users as JIDs, in the same order, with what else
	// the server says about each.
	Entries []BlocklistEntry
}

// BlocklistEntry is one blocked user. The server keys the list by LID and
// gives the phone number alongside.
type BlocklistEntry struct {
	JID JID
	// PN is the user's phone number JID, empty if the server didn't give one.
	PN JID
	// Active is false for a LID the phone number no longer goes by: one
	// person can be listed under several LIDs, at most one of them active.
	Active bool
}

// LIDs returns the blocked JIDs as the server listed them (usually LIDs).
func (bl *Blocklist) LIDs() []JID {
	return exslices.CastFunc[JID](bl.Entries, func(entry BlocklistEntry) JID {
		return entry.JID
	})
}

// IsBlocked reports whether the given JID appears in the blocklist, either as
// a listed JID or as the phone number given for one.
func (bl *Blocklist) IsBlocked(jid JID) bool {
	if jid.IsEmpty() {
		return false
	}
	for _, entry := range bl.Entries {
		if entry.JID == jid || entry.PN == jid {
			return true
		}
	}
	return false
}

// BusinessHoursConfig contains business operating hours of a WhatsApp business.
type BusinessHoursConfig struct {
	DayOfWeek string
	Mode      string
	OpenTime  string
	CloseTime string
}

// Category contains a WhatsApp business category.
type Category struct {
	ID   string
	Name string
}

// BusinessProfile contains the profile information of a WhatsApp business.
type BusinessProfile struct {
	JID                   JID
	Address               string
	Email                 string
	Categories            []Category
	ProfileOptions        map[string]string
	BusinessHoursTimeZone string
	BusinessHours         []BusinessHoursConfig
	// Calling is the business's calling setup (profile_options/business_calling),
	// or nil when the profile has none.
	Calling *BusinessCalling
}

// BusinessCalling is whether people can call a business, as its profile says.
// WhatsApp Web only offers calls to a Cloud API business when Enabled is set,
// bit 2 (value 4) of CallIconVisibility is clear and, if LimitToCountries is
// set, the user's own country is in it; video calls also need VideoEnabled.
type BusinessCalling struct {
	Enabled            bool
	VideoEnabled       bool
	CallIconVisibility int
	// ISO country codes in upper case; empty means no limit.
	LimitToCountries []string
}
