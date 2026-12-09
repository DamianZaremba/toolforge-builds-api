// Copyright (c) 2024 Wikimedia Foundation and contributors.
// All Rights Reserved.
//
// This file is part of Toolforge Builds-Api.
//
// Toolforge Builds-Api is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Toolforge Builds-Api is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with Toolforge Builds-Api. If not, see <http://www.gnu.org/licenses/>.
package internal

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"gitlab.wikimedia.org/repos/toolforge/builds-api/gen"
)

func newTestUserContext(user string) echo.Context {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	return UserContext{
		Context: e.NewContext(req, rec),
		User:    user,
	}
}

func TestEnforceLoggedInForTool(t *testing.T) {
	t.Run("fails when not authenticated", func(t *testing.T) {
		ctx := newTestUserContext("")
		_, err := enforceLoggedInForTool(ctx, "tool-a")
		if err == nil {
			t.Fatalf("Expected error, got nil")
		}
		var httpErr *echo.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != http.StatusUnauthorized {
			t.Fatalf("Expected 401 HTTPError, got %v", err)
		}
	})

	t.Run("fails when path tool does not match X-Toolforge-Tool", func(t *testing.T) {
		ctx := newTestUserContext("tool-a")
		_, err := enforceLoggedInForTool(ctx, "tool-b")
		if err == nil {
			t.Fatalf("Expected error, got nil")
		}
		var httpErr *echo.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != http.StatusUnauthorized {
			t.Fatalf("Expected 401 HTTPError, got %v", err)
		}
	})

	t.Run("succeeds when path tool matches X-Toolforge-Tool", func(t *testing.T) {
		ctx := newTestUserContext("tool-a")
		tool, err := enforceLoggedInForTool(ctx, "tool-a")
		if err != nil {
			t.Fatalf("Expected no error, got %v", err)
		}
		if tool != "tool-a" {
			t.Fatalf("Expected tool %q, got %q", "tool-a", tool)
		}
	})
}

func TestEndpointsRejectMismatchedTool(t *testing.T) {
	api := BuildsApi{}
	follow := false

	cases := []struct {
		name string
		call func(ctx echo.Context) error
	}{
		{
			name: "Logs",
			call: func(ctx echo.Context) error {
				return api.Logs(ctx, "other-tool", "build-1", gen.LogsParams{Follow: &follow})
			},
		},
		{
			name: "Start",
			call: func(ctx echo.Context) error {
				return api.Start(ctx, "other-tool")
			},
		},
		{
			name: "Delete",
			call: func(ctx echo.Context) error {
				return api.Delete(ctx, "other-tool", "build-1")
			},
		},
		{
			name: "Cancel",
			call: func(ctx echo.Context) error {
				return api.Cancel(ctx, "other-tool", "build-1")
			},
		},
		{
			name: "List",
			call: func(ctx echo.Context) error {
				return api.List(ctx, "other-tool")
			},
		},
		{
			name: "Get",
			call: func(ctx echo.Context) error {
				return api.Get(ctx, "other-tool", "build-1")
			},
		},
		{
			name: "Latest",
			call: func(ctx echo.Context) error {
				return api.Latest(ctx, "other-tool")
			},
		},
		{
			name: "Quota",
			call: func(ctx echo.Context) error {
				return api.Quota(ctx, "other-tool")
			},
		},
		{
			name: "Clean",
			call: func(ctx echo.Context) error {
				return api.Clean(ctx, "other-tool")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newTestUserContext("authed-tool")
			err := tc.call(ctx)
			if err == nil {
				t.Fatalf("Expected error for mismatched tool, got nil")
			}
			var httpErr *echo.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Code != http.StatusUnauthorized {
				t.Fatalf("Expected 401 HTTPError, got %v", err)
			}
		})
	}
}
