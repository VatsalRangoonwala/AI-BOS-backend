package customers

import (
	"errors"
	"time"
)

var (
	ErrCustomerNotFound    = errors.New("customer not found or inaccessible")
	ErrInvalidCustomerName = errors.New("customer name is required and cannot be empty")
)

type Customer struct {
	ID                string     `json:"id"`
	BusinessID        string     `json:"businessId"`
	Name              string     `json:"name"`
	Phone             *string    `json:"phone,omitempty"`
	Email             *string    `json:"email,omitempty"`
	Address           *string    `json:"address,omitempty"`
	Notes             *string    `json:"notes,omitempty"`
	ArchivedAt        *time.Time `json:"archivedAt,omitempty"`
	TotalBilledMinor  int64      `json:"totalBilledMinor"`
	TotalPaidMinor    int64      `json:"totalPaidMinor"`
	OutstandingMinor  int64      `json:"outstandingMinor"`
	LastTransactionAt *time.Time `json:"lastTransactionAt,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

type CustomerLedgerEntry struct {
	ID                  string    `json:"id"`
	BusinessID          string    `json:"businessId"`
	CustomerID          string    `json:"customerId"`
	Date                time.Time `json:"date"`
	TransactionType     string    `json:"transactionType"`
	Description         string    `json:"description"`
	ReferenceID         *string   `json:"referenceId,omitempty"`
	ReferenceNumber     *string   `json:"referenceNumber,omitempty"`
	DebitMinor          int64     `json:"debitMinor"`
	CreditMinor         int64     `json:"creditMinor"`
	RunningBalanceMinor int64     `json:"runningBalanceMinor"`
}

type CustomerLedgerSummary struct {
	CustomerID             string                `json:"customerId"`
	TotalBilledMinor       int64                 `json:"totalBilledMinor"`
	TotalPaidMinor         int64                 `json:"totalPaidMinor"`
	AllocatedMinor         int64                 `json:"allocatedMinor"`
	UnallocatedCreditMinor int64                 `json:"unallocatedCreditMinor"`
	OutstandingMinor       int64                 `json:"outstandingMinor"`
	OverdueMinor           int64                 `json:"overdueMinor"`
	Currency               string                `json:"currency"`
	LastTransactionAt      *time.Time            `json:"lastTransactionAt,omitempty"`
	Entries                []CustomerLedgerEntry `json:"entries"`
}

type CreateCustomerInput struct {
	Name     string  `json:"name"`
	FullName string  `json:"fullName,omitempty"`
	Phone    *string `json:"phone,omitempty"`
	Mobile   *string `json:"mobile,omitempty"`
	Email    *string `json:"email,omitempty"`
	Address  *string `json:"address,omitempty"`
	Notes    *string `json:"notes,omitempty"`
}

type UpdateCustomerInput struct {
	Name     *string `json:"name,omitempty"`
	FullName *string `json:"fullName,omitempty"`
	Phone    *string `json:"phone,omitempty"`
	Mobile   *string `json:"mobile,omitempty"`
	Email    *string `json:"email,omitempty"`
	Address  *string `json:"address,omitempty"`
	Notes    *string `json:"notes,omitempty"`
}

type ListCustomersQuery struct {
	Query  string
	Limit  int
	Cursor string
}
