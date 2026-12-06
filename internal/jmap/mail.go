package jmap

import "time"

// Mailbox is the subset of RFC 8621 Mailbox the bridge uses.
type Mailbox struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	ParentID     *string `json:"parentId"`
	Role         *string `json:"role"`
	TotalEmails  int     `json:"totalEmails"`
	UnreadEmails int     `json:"unreadEmails"`
}

type EmailAddress struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Email is the subset of RFC 8621 Email the bridge uses. Note: in Mailflare, Size is
// text + html + attachment sizes, NOT the raw byte length. RFC822.SIZE must come from
// the downloaded blob.
type Email struct {
	ID         string          `json:"id"`
	BlobID     string          `json:"blobId"`
	MailboxIDs map[string]bool `json:"mailboxIds"`
	Keywords   map[string]bool `json:"keywords"`
	Size       int64           `json:"size"`
	ReceivedAt time.Time       `json:"receivedAt"`
	MessageID  []string        `json:"messageId"`
	Subject    string          `json:"subject"`
	From       []EmailAddress  `json:"from"`
}

type GetResponse[T any] struct {
	AccountID string   `json:"accountId"`
	State     string   `json:"state"`
	List      []T      `json:"list"`
	NotFound  []string `json:"notFound"`
}

type QueryResponse struct {
	AccountID  string   `json:"accountId"`
	QueryState string   `json:"queryState"`
	IDs        []string `json:"ids"`
	Position   int      `json:"position"`
	Total      *int     `json:"total"`
}

type ChangesResponse struct {
	AccountID      string   `json:"accountId"`
	OldState       string   `json:"oldState"`
	NewState       string   `json:"newState"`
	HasMoreChanges bool     `json:"hasMoreChanges"`
	Created        []string `json:"created"`
	Updated        []string `json:"updated"`
	Destroyed      []string `json:"destroyed"`
}
