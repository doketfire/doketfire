package apiv1

import (
	"net/http"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/queryv1"
)

func (s *Server) handleCountRecords(w http.ResponseWriter, r *http.Request) {
	if err := rejectInclude(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	collection := r.PathValue("name")
	var policyExpr queryv1.Expr
	var filterFields []string
	if s.policy != nil {
		t, ok := s.table(collection)
		if !ok {
			s.writeError(w, r, apperr.E("policy.count", apperr.CodeNotFound, "collection not found", nil))
			return
		}
		listPolicy, err := s.policy.CompileCount(t, s.principal(r))
		if err != nil {
			s.writeError(w, r, policyError("policy.count", err))
			return
		}
		policyExpr = listPolicy.Filter
		filterFields = listPolicy.FilterFields
	}
	count, err := s.query.Count(r.Context(), queryv1.CountRequest{
		Collection:   collection,
		Filter:       r.URL.Query().Get("filter"),
		Policy:       policyExpr,
		FilterFields: filterFields,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": count})
}

func (s *Server) handleAggregateRecords(w http.ResponseWriter, r *http.Request) {
	if err := rejectInclude(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	collection := r.PathValue("name")
	function := r.URL.Query().Get("function")
	if function == "" {
		function = r.URL.Query().Get("aggregate")
	}
	if function == "" {
		function = "count"
	}
	var policyExpr queryv1.Expr
	var filterFields []string
	if s.policy != nil {
		t, ok := s.table(collection)
		if !ok {
			s.writeError(w, r, apperr.E("policy.aggregate", apperr.CodeNotFound, "collection not found", nil))
			return
		}
		listPolicy, err := s.policy.CompileAggregate(t, s.principal(r))
		if err != nil {
			s.writeError(w, r, policyError("policy.aggregate", err))
			return
		}
		policyExpr = listPolicy.Filter
		filterFields = listPolicy.FilterFields
	}
	result, err := s.query.Aggregate(r.Context(), queryv1.AggregateRequest{
		Collection:   collection,
		Filter:       r.URL.Query().Get("filter"),
		Policy:       policyExpr,
		FilterFields: filterFields,
		Function:     function,
		Field:        r.URL.Query().Get("field"),
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
