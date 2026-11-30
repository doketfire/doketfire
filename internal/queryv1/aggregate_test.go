package queryv1

import (
	"context"
	"testing"

	"github.com/doketfire/doketfire/internal/apperr"
)

func TestCountAppliesPolicyBeforeCounting(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)

	ctx := context.Background()
	total, err := svc.Count(ctx, CountRequest{Collection: "items"})
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if total != 5 {
		t.Fatalf("total = %d, want 5", total)
	}

	policy := &Binary{Op: OpEq, Left: &Field{Path: "active"}, Right: &Literal{Value: true}}
	active, err := svc.Count(ctx, CountRequest{Collection: "items", Policy: policy})
	if err != nil {
		t.Fatalf("Count policy: %v", err)
	}
	if active != 3 {
		t.Fatalf("active = %d, want 3", active)
	}

	_, err = svc.Count(ctx, CountRequest{
		Collection:   "items",
		Filter:       "note = 'note b'",
		FilterFields: []string{"id", "title", "active", "created_at", "updated_at", "version"},
	})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("hidden filter error = %v, want validation", err)
	}
}

func TestAggregateAppliesPolicyAndValidatesField(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)
	ctx := context.Background()

	sum, err := svc.Aggregate(ctx, AggregateRequest{Collection: "items", Function: "sum", Field: "score"})
	if err != nil {
		t.Fatalf("Aggregate sum: %v", err)
	}
	if sum.Count != 5 {
		t.Fatalf("count = %d, want 5", sum.Count)
	}

	policy := &Binary{Op: OpEq, Left: &Field{Path: "active"}, Right: &Literal{Value: true}}
	sum, err = svc.Aggregate(ctx, AggregateRequest{Collection: "items", Function: "sum", Field: "score", Policy: policy})
	if err != nil {
		t.Fatalf("Aggregate policy: %v", err)
	}
	if sum.Count != 3 {
		t.Fatalf("count = %d, want 3", sum.Count)
	}

	_, err = svc.Aggregate(ctx, AggregateRequest{
		Collection:   "items",
		Function:     "sum",
		Field:        "score",
		FilterFields: []string{"id", "active", "created_at", "updated_at", "version"},
	})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("hidden aggregate field error = %v, want validation", err)
	}

	_, err = svc.Aggregate(ctx, AggregateRequest{Collection: "items", Function: "median", Field: "score"})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("median error = %v, want validation", err)
	}
}

func TestCompilerEndsWith(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)

	page, err := svc.List(context.Background(), ListRequest{
		Collection: "items",
		Limit:      4,
		Policy:     &Binary{Op: OpEndsWith, Left: &Field{Path: "title"}, Right: &Literal{Value: "basics"}},
	})
	if err != nil {
		t.Fatalf("List endsWith: %v", err)
	}
	if len(page.Records) != 1 || page.Records[0]["id"] != "01A" {
		t.Fatalf("endsWith records = %v", page.Records)
	}
}
