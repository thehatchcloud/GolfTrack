// Package shots ports the shot half of rounds/services.py: add_shot,
// undo_last_shot, update_shot and delete_shot.
//
// Two invariants live here and they are the reason every operation is a
// transaction: shot_number is sequential and gap-free within a hole, and
// round_holes.strokes equals that hole's shot count.
//
// Both are maintained in record hooks rather than only in the service
// functions, so the stroke cache and the numbering stay correct whichever path
// wrote the shot — the custom routes below, the generated shots endpoints the
// round owner can also call, or the Admin UI.
package shots

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/pocketbase/dbx"
	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase/core"

	"github.com/thehatchcloud/golftrack/pocketbase/internal/apierr"
	"github.com/thehatchcloud/golftrack/pocketbase/internal/collections"
	"github.com/thehatchcloud/golftrack/pocketbase/internal/hooks/domain/roundholes"
	"github.com/thehatchcloud/golftrack/pocketbase/internal/records"
)

// clubMaxLength mirrors the Django ShotIn validator and the `club` field bound
// in pb_schema.json.
const clubMaxLength = 32

// Register binds the shot hooks and custom routes. Called from
// internal/hooks.Register.
func Register(app core.App) {
	registerStrokeCache(app)
	registerRenumbering(app)
	registerRoutes(app)
}

// registerStrokeCache keeps round_holes.strokes equal to the hole's shot count,
// and refuses to score a round that is already finished.
//
// The recount runs after e.Next(), which is the write itself, so it counts the
// shot that was just inserted. When the caller is one of the service functions
// below, both statements are inside the same transaction and the cache can
// never be observed out of step with the shots it counts.
func registerStrokeCache(app core.App) {
	app.OnRecordCreate(collections.NameShots).BindFunc(func(e *core.RecordEvent) error {
		if err := requireInProgressRound(e.App, e.Record); err != nil {
			return err
		}

		if err := e.Next(); err != nil {
			return err
		}

		return roundholes.RefreshStrokes(e.App, e.Record.GetString(collections.FieldRoundHole))
	})

	app.OnRecordUpdate(collections.NameShots).BindFunc(func(e *core.RecordEvent) error {
		if err := requireInProgressRound(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})
}

// registerRenumbering closes the gap a mid-hole delete leaves behind.
//
// Django issues one `UPDATE ... SET shot_number = shot_number - 1 WHERE
// shot_number > n`, and a per-record loop would be worse than that anyway: it
// would rewrite the first later shot into a slot the delete had not yet vacated
// in its own index entry, and collide with the unique (round_hole, shot_number)
// index. See renumberAfter for why a single statement is not enough either.
func registerRenumbering(app core.App) {
	app.OnRecordDelete(collections.NameShots).BindFunc(func(e *core.RecordEvent) error {
		cascadingDelete, err := isCascadingDelete(e.App, e.Record)
		if err != nil {
			return err
		}

		// When the parent round/hole is being deleted, every shot is being removed
		// anyway, so renumbering is unnecessary and can collide with sibling
		// deletes still in flight.
		if !cascadingDelete {
			if err := requireInProgressRound(e.App, e.Record); err != nil {
				return err
			}
		}

		roundHoleID := e.Record.GetString(collections.FieldRoundHole)
		deletedNumber := e.Record.GetInt(collections.FieldShotNumber)

		if err := e.Next(); err != nil {
			return err
		}

		if cascadingDelete {
			return nil
		}

		if err := renumberAfter(e.App, roundHoleID, deletedNumber); err != nil {
			return err
		}

		return roundholes.RefreshStrokes(e.App, roundHoleID)
	})
}

func isCascadingDelete(app core.App, shot *core.Record) (bool, error) {
	hole, err := findOrGone(app, collections.NameRoundHoles, shot.GetString(collections.FieldRoundHole))
	if err != nil {
		return false, err
	}
	if hole == nil {
		return true, nil
	}

	round, err := findOrGone(app, collections.NameRounds, hole.GetString(collections.FieldRound))
	if err != nil {
		return false, err
	}

	return round == nil, nil
}

// renumberAfter decrements every shot_number above deletedNumber on the hole,
// in two statements that route the rows through a band the index cannot
// collide in.
//
// One statement is not enough. SQLite checks the unique (round_hole,
// shot_number) index per row as it rewrites, in the order its scan happens to
// visit the rows — which is insertion (rowid) order, not shot_number order. So
// `3 -> 2` executed before `2 -> 1` fails, and whether it is executed first
// depends only on which of the two rows was written to the table first. Shots
// added through the round routes always append, so their two orders agree; a
// shot written straight through the generated record endpoint — which the
// round's owner is allowed to do — can put them out of step, and then a later
// delete on that hole fails with a UNIQUE constraint violation.
//
// Negating first sidesteps the ordering question entirely: negation is
// injective, so the intermediate values are unique among themselves, and they
// cannot collide with the untouched rows at or below deletedNumber because
// those are positive. The second statement brings them back one lower. Both run
// inside the transaction PocketBase wraps the delete in, so a failure leaves no
// negative shot_number behind.
func renumberAfter(app core.App, roundHoleID string, deletedNumber int) error {
	shift := []string{
		"UPDATE {{" + collections.NameShots + "}} SET [[shot_number]] = -[[shot_number]] " +
			"WHERE [[round_hole]] = {:roundHole} AND [[shot_number]] > {:shotNumber}",
		"UPDATE {{" + collections.NameShots + "}} SET [[shot_number]] = -[[shot_number]] - 1 " +
			"WHERE [[round_hole]] = {:roundHole} AND [[shot_number]] < 0",
	}

	for _, statement := range shift {
		_, err := app.DB().
			NewQuery(statement).
			Bind(dbx.Params{"roundHole": roundHoleID, "shotNumber": deletedNumber}).
			Execute()
		if err != nil {
			return fmt.Errorf("renumber shots after %d on round hole %q: %w", deletedNumber, roundHoleID, err)
		}
	}

	return nil
}

// requireInProgressRound rejects a shot write once its round is completed.
//
// A round that cannot be found is not a rejection: cascade deletes remove a
// round before its holes and shots, so cancelling a round legitimately reaches
// this hook with the round row already gone.
func requireInProgressRound(app core.App, shot *core.Record) error {
	hole, err := findOrGone(app, collections.NameRoundHoles, shot.GetString(collections.FieldRoundHole))
	if err != nil || hole == nil {
		return err
	}

	round, err := findOrGone(app, collections.NameRounds, hole.GetString(collections.FieldRound))
	if err != nil || round == nil {
		return err
	}

	if round.GetString(collections.FieldStatus) != collections.RoundStatusInProgress {
		return validation.Errors{
			collections.FieldRoundHole: errors.New("round is already completed"),
		}
	}

	return nil
}

// findOrGone returns (nil, nil) when the record does not exist.
func findOrGone(app core.App, collection, id string) (*core.Record, error) {
	record, err := app.FindRecordById(collection, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load %s %q: %w", collection, id, err)
	}

	return record, nil
}

// Add ports add_shot: append a shot to a hole and leave the stroke cache
// matching. Returns the hole the shot landed on.
func Add(app core.App, userID, roundID string, holeNumber int, club string) (*core.Record, error) {
	return AddWithID(app, userID, roundID, holeNumber, club, "")
}

// shotIDPattern is PocketBase's own record id format (the shots collection's
// id field: 15 characters of [a-z0-9]), so a client-chosen id is
// indistinguishable from a generated one.
var shotIDPattern = regexp.MustCompile(`^[a-z0-9]{15}$`)

// AddWithID is Add with an optional id chosen by the client, which makes the
// write idempotent. The offline queue needs that: when a shot request reaches
// the server but its response is lost (the signal drops mid-request), the
// client cannot tell whether the shot was saved, and replaying it without an
// id would record the shot twice. With an id, a replay of a shot that is
// already on that hole returns the hole unchanged instead.
//
// The existing-shot check runs before the in-progress check on purpose: a
// shot saved just before the round was completed must still answer its
// replay with success, not "Round is already completed", or the client would
// report a shot as lost that the round already has.
//
// An empty shotID keeps the old behaviour: the server generates the id.
func AddWithID(app core.App, userID, roundID string, holeNumber int, club, shotID string) (*core.Record, error) {
	club, err := validateClub(club)
	if err != nil {
		return nil, err
	}

	if shotID != "" {
		if !shotIDPattern.MatchString(shotID) {
			return nil, apierr.Validation("Shot id must be 15 lowercase letters or digits")
		}
		if hole, found, err := existingShot(app, userID, roundID, holeNumber, shotID); found {
			return hole, err
		}
	}

	var hole *core.Record

	txErr := app.RunInTransaction(func(txApp core.App) error {
		hole, err = openHole(txApp, roundID, holeNumber, userID)
		if err != nil {
			return err
		}

		// The highest number so far, asked of the database as one row rather
		// than as the whole shot list — this runs inside the write transaction,
		// so anything it does not need to load is time every other writer
		// spends queued behind it.
		lastNumber, err := records.LastShotNumber(txApp, hole.Id)
		if err != nil {
			return err
		}
		nextNumber := lastNumber + 1

		shotsCollection, err := txApp.FindCollectionByNameOrId(collections.NameShots)
		if err != nil {
			return fmt.Errorf("find %s collection: %w", collections.NameShots, err)
		}

		shot := core.NewRecord(shotsCollection)
		if shotID != "" {
			shot.Set("id", shotID)
		}
		shot.Set(collections.FieldRoundHole, hole.Id)
		shot.Set(collections.FieldShotNumber, nextNumber)
		shot.Set(collections.FieldClub, club)

		// The unique (round_hole, shot_number) index is the backstop here: if a
		// concurrent add read the same last shot, one of the two saves is
		// rejected rather than both landing on the same number.
		if err := txApp.Save(shot); err != nil {
			return fmt.Errorf("add shot to hole %d of round %q: %w", holeNumber, roundID, err)
		}

		return nil
	})
	if txErr != nil {
		// Two replays of the same shot racing each other: the loser's insert
		// fails on the primary key, and the winner's shot is the answer.
		if shotID != "" {
			if existing, found, err := existingShot(app, userID, roundID, holeNumber, shotID); found {
				return existing, err
			}
		}
		return nil, txErr
	}

	return hole, nil
}

// existingShot looks for a shot already saved under shotID. found is false
// only when there is no such shot, and the caller should go on to create it.
// A shot with that id on this golfer's hole is a replay (the hole, no error);
// anywhere else the id is taken (409), and a round or hole this golfer cannot
// see is the usual 404.
func existingShot(app core.App, userID, roundID string, holeNumber int, shotID string) (hole *core.Record, found bool, err error) {
	shot, err := app.FindRecordById(collections.NameShots, shotID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("find shot %q: %w", shotID, err)
	}

	hole, _, err = records.FindRoundHoleAndRound(app, roundID, holeNumber, userID)
	if err != nil {
		return nil, true, err
	}

	if shot.GetString(collections.FieldRoundHole) != hole.Id {
		return nil, true, apierr.Conflict("Shot id is already in use")
	}

	return hole, true, nil
}

// Undo ports undo_last_shot: remove the highest-numbered shot on the hole, and
// do nothing at all when the hole has none.
func Undo(app core.App, userID, roundID string, holeNumber int) (*core.Record, error) {
	var hole *core.Record

	err := app.RunInTransaction(func(txApp core.App) error {
		var err error
		hole, err = openHole(txApp, roundID, holeNumber, userID)
		if err != nil {
			return err
		}

		last, err := records.LastShot(txApp, hole.Id)
		if err != nil {
			return err
		}
		if last == nil {
			return nil
		}

		if err := txApp.Delete(last); err != nil {
			return fmt.Errorf("undo shot %d on hole %d of round %q: %w",
				last.GetInt(collections.FieldShotNumber), holeNumber, roundID, err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return hole, nil
}

// UpdateClub ports update_shot. It is the one shot operation that touches
// neither the numbering nor the stroke cache.
func UpdateClub(app core.App, userID, roundID string, holeNumber int, shotID, club string) (*core.Record, error) {
	club, err := validateClub(club)
	if err != nil {
		return nil, err
	}

	var shot *core.Record

	txErr := app.RunInTransaction(func(txApp core.App) error {
		hole, err := openHole(txApp, roundID, holeNumber, userID)
		if err != nil {
			return err
		}

		shot, err = records.FindShot(txApp, hole.Id, shotID)
		if err != nil {
			return err
		}

		shot.Set(collections.FieldClub, club)
		if err := txApp.Save(shot); err != nil {
			return fmt.Errorf("update shot %q: %w", shotID, err)
		}

		return nil
	})
	if txErr != nil {
		return nil, txErr
	}

	return shot, nil
}

// Delete ports delete_shot: remove a shot from anywhere in the hole and close
// the gap it leaves. Returns the hole the shot was on.
func Delete(app core.App, userID, roundID string, holeNumber int, shotID string) (*core.Record, error) {
	var hole *core.Record

	err := app.RunInTransaction(func(txApp core.App) error {
		var err error
		hole, err = openHole(txApp, roundID, holeNumber, userID)
		if err != nil {
			return err
		}

		shot, err := records.FindShot(txApp, hole.Id, shotID)
		if err != nil {
			return err
		}

		if err := txApp.Delete(shot); err != nil {
			return fmt.Errorf("delete shot %q: %w", shotID, err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return hole, nil
}

// openHole resolves (round, hole_number) for an owner and refuses the write if
// the round is finished — the two lines every Django shot service opens with.
//
// The round comes back from the lookup rather than being fetched again for the
// status check: this runs inside the write transaction, and the second read was
// of a row the first had already returned.
func openHole(app core.App, roundID string, holeNumber int, userID string) (*core.Record, error) {
	hole, round, err := records.FindRoundHoleAndRound(app, roundID, holeNumber, userID)
	if err != nil {
		return nil, err
	}

	if err := records.RequireInProgress(round); err != nil {
		return nil, err
	}

	return hole, nil
}

// validateClub ports ShotIn.clean_club.
func validateClub(club string) (string, error) {
	club = strings.TrimSpace(club)
	if club == "" {
		return "", apierr.Validation("Club is required")
	}
	if len(club) > clubMaxLength {
		return "", apierr.Validation("Club name is too long")
	}

	return club, nil
}
