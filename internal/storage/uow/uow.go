package uow

import (
	"context"

	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/domain/db"
)

type UnitOfWork interface {
	Close(ctx context.Context)
	Commit(ctx context.Context, message string) error

	SwitchDatabase(ctx context.Context, database string) error

	ConfigUseCase() domain.ConfigUseCase
	DoltRemoteUseCase() domain.DoltRemoteUseCase

	IssueUseCase() domain.IssueUseCase
	DependencyUseCase() domain.DependencyUseCase
	LabelUseCase() domain.LabelUseCase
	CommentUseCase() domain.CommentUseCase
	RawSQLUseCase() domain.RawSQLUseCase
	EventsJournalUseCase() domain.EventsJournalUseCase
	ProvenanceUseCase() domain.ProvenanceUseCase
}

type UnitOfWorkProvider interface {
	NewUOW(ctx context.Context) (UnitOfWork, error)
	Close(ctx context.Context) error
}

func NewUOW(ctx context.Context, p TxProvider) (UnitOfWork, error) {
	tx, err := p.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	return &baseUOW{tx: tx}, nil
}

type baseUOW struct {
	tx Tx

	configUseCase domain.ConfigUseCase
	remoteUseCase domain.DoltRemoteUseCase

	issueUseCase         domain.IssueUseCase
	dependencyUseCase    domain.DependencyUseCase
	labelUseCase         domain.LabelUseCase
	commentUseCase       domain.CommentUseCase
	rawSQLUseCase        domain.RawSQLUseCase
	eventsJournalUseCase domain.EventsJournalUseCase
	provenanceUseCase    domain.ProvenanceUseCase
}

func (u *baseUOW) Commit(ctx context.Context, message string) error {
	return u.tx.Commit(ctx, message)
}

// CommitScoped commits through the transaction's scoped commit when it has
// one (the Dolt server transaction), else with the plain SQL COMMIT.
func (u *baseUOW) CommitScoped(ctx context.Context, tables []string, message string) error {
	if scoped, ok := u.tx.(scopedCommitTx); ok {
		return scoped.CommitScoped(ctx, tables, message)
	}
	return u.tx.Commit(ctx, "")
}

// scopedCommitTx is the optional Tx half of ScopedCommitter.
type scopedCommitTx interface {
	CommitScoped(ctx context.Context, tables []string, message string) error
}

func (u *baseUOW) Close(ctx context.Context) {
	u.tx.RollbackUnlessCommitted(ctx)
}

func (u *baseUOW) SwitchDatabase(ctx context.Context, database string) error {
	return db.NewDDLSQLRepository(u.tx.Runner()).UseDatabase(ctx, database)
}

func (u *baseUOW) ConfigUseCase() domain.ConfigUseCase {
	if u.configUseCase == nil {
		u.configUseCase = domain.NewConfigUseCase(db.NewConfigSQLRepository(u.tx.Runner()))
	}
	return u.configUseCase
}

func (u *baseUOW) DoltRemoteUseCase() domain.DoltRemoteUseCase {
	if u.remoteUseCase == nil {
		u.remoteUseCase = domain.NewDoltRemoteUseCase(db.NewRemoteSQLRepository(u.tx.Runner()))
	}
	return u.remoteUseCase
}

func (u *baseUOW) IssueUseCase() domain.IssueUseCase {
	if u.issueUseCase == nil {
		runner := u.tx.Runner()
		u.issueUseCase = domain.NewIssueUseCase(
			db.NewIssueSQLRepository(runner),
			db.NewDependencySQLRepository(runner),
			db.NewLabelSQLRepository(runner),
			db.NewChildCounterSQLRepository(runner),
			db.NewCommentSQLRepository(runner),
			db.NewConfigSQLRepository(runner),
			db.NewEventsSQLRepository(runner),
			u.LabelUseCase(),
			u.DependencyUseCase(),
		)
	}
	return u.issueUseCase
}

func (u *baseUOW) DependencyUseCase() domain.DependencyUseCase {
	if u.dependencyUseCase == nil {
		u.dependencyUseCase = domain.NewDependencyUseCase(db.NewDependencySQLRepository(u.tx.Runner()))
	}
	return u.dependencyUseCase
}

func (u *baseUOW) LabelUseCase() domain.LabelUseCase {
	if u.labelUseCase == nil {
		u.labelUseCase = domain.NewLabelUseCase(db.NewLabelSQLRepository(u.tx.Runner()))
	}
	return u.labelUseCase
}

func (u *baseUOW) CommentUseCase() domain.CommentUseCase {
	if u.commentUseCase == nil {
		u.commentUseCase = domain.NewCommentUseCase(db.NewCommentSQLRepository(u.tx.Runner()))
	}
	return u.commentUseCase
}

func (u *baseUOW) RawSQLUseCase() domain.RawSQLUseCase {
	if u.rawSQLUseCase == nil {
		u.rawSQLUseCase = domain.NewRawSQLUseCase(db.NewRawSQLRepository(u.tx.Runner()))
	}
	return u.rawSQLUseCase
}

// EventsJournalUseCase serves `bd events` in proxied-server mode. The journal
// is clone-local operational state reached through the same pinned transaction
// as every other repository, so a caller needs no raw SQL connection for it.
func (u *baseUOW) EventsJournalUseCase() domain.EventsJournalUseCase {
	if u.eventsJournalUseCase == nil {
		u.eventsJournalUseCase = domain.NewEventsJournalUseCase(db.NewEventsJournalSQLRepository(u.tx.Runner()))
	}
	return u.eventsJournalUseCase
}

// ProvenanceUseCase serves `bd provenance` in proxied-server mode: the
// append-only event log through the pinned transaction, the unit-of-work twin
// of the two store backends' provenance methods (GH#8694). It records nothing
// for the hook buffer — provenance fires no hook on any plumbing; the parity
// reason is in notifying_parity_test.go.
func (u *baseUOW) ProvenanceUseCase() domain.ProvenanceUseCase {
	if u.provenanceUseCase == nil {
		u.provenanceUseCase = domain.NewProvenanceUseCase(db.NewProvenanceRepository(u.tx.Runner()))
	}
	return u.provenanceUseCase
}
