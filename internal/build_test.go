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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goharbor/go-client/pkg/harbor"
	"github.com/labstack/echo/v4"
	log "github.com/sirupsen/logrus"
	tektonPipeline "github.com/tektoncd/pipeline/pkg/apis/pipeline"
	tektonPipelineV1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	tektonFake "github.com/tektoncd/pipeline/pkg/client/clientset/versioned/fake"
	"gitlab.wikimedia.org/repos/toolforge/builds-api/gen"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sRuntime "k8s.io/apimachinery/pkg/runtime"
	k8sFake "k8s.io/client-go/kubernetes/fake"
	k8sTesting "k8s.io/client-go/testing"
	knative "knative.dev/pkg/apis/duck/v1"
)

func TestMain(m *testing.M) {
	log.SetLevel(log.DebugLevel)
	code := m.Run()
	os.Exit(code)
}

func getContextWithRequest(method string, path string, body io.Reader) (*echo.Context, *httptest.ResponseRecorder) {

	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, body)
	ctx := e.NewContext(req, rec)
	return &ctx, rec
}

func getFakePipelineRun(name string, toolName string, imageName string, status *knative.Status, timeSeparation int) tektonPipelineV1.PipelineRun {
	harborHost := "harbor.local"
	harborImage := fmt.Sprintf("%s/tool-%s/%s:latest", harborHost, toolName, imageName)
	fields := tektonPipelineV1.PipelineRunStatusFields{}
	if status == nil {
		status = &knative.Status{Conditions: knative.Conditions{{Reason: "Cancelled", Status: "False"}}}
	} else {
		if status.Conditions[0].Status != "Unknown" {
			fields = tektonPipelineV1.PipelineRunStatusFields{
				CompletionTime: &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
			}
		}
	}
	return tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{
			Name: name, Namespace: "dummy-namespace",
			CreationTimestamp: v1.Time{Time: time.Date(2023, 6, 8, 23, 0+timeSeparation, 0, 0, time.UTC)},
			Labels:            map[string]string{"user": toolName}},
		Spec: tektonPipelineV1.PipelineRunSpec{
			Params: tektonPipelineV1.Params{
				tektonPipelineV1.Param{
					Name:  "APP_IMAGE",
					Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: harborImage},
				},
			},
		},
		Status: tektonPipelineV1.PipelineRunStatus{
			Status:                  *status,
			PipelineRunStatusFields: fields,
		},
	}
}

func getFakeTaskRun(pipelineRunName string, toolName string, imageDigest string) (*tektonPipelineV1.TaskRun, []tektonPipelineV1.ChildStatusReference) {
	taskRun := tektonPipelineV1.TaskRun{
		ObjectMeta: v1.ObjectMeta{
			Name:      fmt.Sprintf("%s-build-from-git", pipelineRunName),
			Namespace: BuildNamespace,
			Labels:    map[string]string{"user": toolName, tektonPipeline.PipelineRunLabelKey: pipelineRunName},
		},
		Status: tektonPipelineV1.TaskRunStatus{
			TaskRunStatusFields: tektonPipelineV1.TaskRunStatusFields{
				Results: []tektonPipelineV1.TaskRunResult{
					{Name: "APP_IMAGE_DIGEST", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: imageDigest}},
				},
			},
		},
	}
	childReferences := []tektonPipelineV1.ChildStatusReference{
		{TypeMeta: k8sRuntime.TypeMeta{Kind: "TaskRun"}, Name: taskRun.Name, PipelineTaskName: "build-from-git"},
	}
	return &taskRun, childReferences
}

func TestToolNameToHarborProjectNameReturnsErrorIfNameIsInvalidToolforgeToolName(t *testing.T) {
	invalidToolNames := []string{
		"_username",
		".example",
		"name$",
		"123_",
		"my username",
		"!invalid",
	}
	for _, toolName := range invalidToolNames {
		_, err := ToolNameToHarborProjectName(toolName)
		if err == nil {
			t.Fatalf("I was expecting an error, got: %s", err)
		}
	}
}

func TestParseBuildOptionAnnotation(t *testing.T) {
	run := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{
			Name: "build",
			Annotations: map[string]string{
				useLatestVersionsAnnotation:     "true",
				useDeprecatedVersionsAnnotation: "false",
			},
		},
	}

	if value := parseBuildOptionAnnotation(run, useLatestVersionsAnnotation, false); !value {
		t.Fatalf("Expected latest option annotation to be true; got value=%v", value)
	}

	if value := parseBuildOptionAnnotation(run, useDeprecatedVersionsAnnotation, false); value {
		t.Fatalf("Expected deprecated option annotation to be true; got value=%v", value)
	}

	if value := parseBuildOptionAnnotation(run, "builds-api/unknown-annotation", true); !value {
		t.Fatalf("Expected default option annotation to be true; got value=%v", value)
	}
}

func TestGetBuildIsOutdatedBuilder(t *testing.T) {
	supported := supportedBuildImages{
		Stable:     buildImages{Builder: "stable-dummy-builder", Runner: "stable-dummy-runner"},
		Latest:     buildImages{Builder: "latest-dummy-builder", Runner: "latest-dummy-runner"},
		Deprecated: buildImages{Builder: "deprecated-dummy-builder", Runner: "deprecated-dummy-runner"},
	}
	oldBuilder := "old-dummy-builder"
	oldRunner := "old-dummy-runner"

	tests := []struct {
		name             string
		images           buildImages
		useLatest        string
		useDeprecated    string
		expectedOutdated bool
	}{
		{name: "stable with stable builder", images: supported.Stable, useLatest: "false", useDeprecated: "false", expectedOutdated: false},
		{name: "stable with old builder", images: buildImages{Builder: oldBuilder, Runner: supported.Stable.Runner}, useLatest: "false", useDeprecated: "false", expectedOutdated: true},
		{name: "stable with old runner", images: buildImages{Builder: supported.Stable.Builder, Runner: oldRunner}, useLatest: "false", useDeprecated: "false", expectedOutdated: true},

		{name: "latest with latest builder", images: supported.Latest, useLatest: "true", useDeprecated: "false", expectedOutdated: false},
		{name: "latest with old builder", images: buildImages{Builder: oldBuilder, Runner: supported.Latest.Runner}, useLatest: "true", useDeprecated: "false", expectedOutdated: true},
		{name: "latest with old runner", images: buildImages{Builder: supported.Latest.Builder, Runner: oldRunner}, useLatest: "true", useDeprecated: "false", expectedOutdated: true},

		{name: "deprecated with deprecated builder", images: supported.Deprecated, useLatest: "false", useDeprecated: "true", expectedOutdated: false},
		{name: "deprecated with old builder", images: buildImages{Builder: oldBuilder, Runner: supported.Deprecated.Runner}, useLatest: "false", useDeprecated: "true", expectedOutdated: true},
		{name: "deprecated with old runner", images: buildImages{Builder: supported.Deprecated.Builder, Runner: oldRunner}, useLatest: "false", useDeprecated: "true", expectedOutdated: true},

		{name: "stable with latest builder", images: buildImages{Builder: supported.Latest.Builder, Runner: supported.Stable.Runner}, useLatest: "false", useDeprecated: "false", expectedOutdated: true},
		{name: "stable with latest runner", images: buildImages{Builder: supported.Stable.Builder, Runner: supported.Latest.Runner}, useLatest: "false", useDeprecated: "false", expectedOutdated: true},

		{name: "stable with deprecated builder", images: buildImages{Builder: supported.Deprecated.Builder, Runner: supported.Stable.Runner}, useLatest: "false", useDeprecated: "false", expectedOutdated: true},
		{name: "stable with deprecated runner", images: buildImages{Builder: supported.Stable.Builder, Runner: supported.Deprecated.Runner}, useLatest: "false", useDeprecated: "false", expectedOutdated: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := tektonPipelineV1.PipelineRun{
				ObjectMeta: v1.ObjectMeta{
					Name:      "build",
					Namespace: BuildNamespace,
					Annotations: map[string]string{
						useLatestVersionsAnnotation:     tt.useLatest,
						useDeprecatedVersionsAnnotation: tt.useDeprecated,
					},
				},
				Spec: tektonPipelineV1.PipelineRunSpec{
					Params: []tektonPipelineV1.Param{
						{Name: "BUILDER_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: tt.images.Builder}},
						{Name: "RUN_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: tt.images.Runner}},
					},
				},
			}
			build := getBuild(run, nil, supported)
			if *build.IsOutdated != tt.expectedOutdated {
				t.Fatalf("Got unexpected is outdated, expected '%v', got '%v'", tt.expectedOutdated, *build.IsOutdated)
			}
		})
	}
}

func TestToolNameToHarborProjectNameReturnsCorrectHarborProjectName(t *testing.T) {
	testToolNames := [][]string{
		{
			"my-user--name",
			"tool-my-user-char.sep-name",
		},
		{
			"hello---world",
			"tool-hello-char.sep-char.sep-world",
		},
		{
			"this-is--a---123----user",
			"tool-this-is-char.sep-a-char.sep-char.sep-123-char.sep-char.sep-char.sep-user",
		},
		{
			"wikidata-redirects-conflicts-reports",
			"tool-wikidata-redirects-conflicts-reports",
		},
		{
			"wdq_checker",
			"tool-wdq_checker",
		},
		{
			"mixed_-_special-_-chars",
			"tool-mixed_char.sep-char.sep_special-char.sep_char.sep-chars",
		},
	}

	for index, test := range testToolNames {
		toolName := test[0]
		expected := test[1]
		result, err := ToolNameToHarborProjectName(toolName)
		if err != nil {
			t.Fatalf("Unexpected error: %s", err)
		}
		if result != expected {
			t.Fatalf(
				"Test %d failed, expected: %s, got: %s",
				index,
				expected,
				result,
			)
		}
	}
}

func TestCreateHarborProjectForToolReturnsErrorIfHarborApiReturnsUnexpectedError(t *testing.T) {
	api := BuildsApi{
		Clients: Clients{},
		Config:  Config{},
	}
	testCases := map[string]func() *httptest.Server{
		"Unauthorized": func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusUnauthorized)
				_, _ = rw.Write([]byte(fmt.Sprintf(`{"errors":[{ "code": "%d", "message": "dummy error" }]}`, http.StatusUnauthorized)))
			})
			return httptest.NewServer(mux)
		},
		"BadGateway": func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				rw.WriteHeader(http.StatusBadGateway)
			})
			return httptest.NewServer(mux)
		},
		"GatewayTimeout": func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				rw.WriteHeader(http.StatusGatewayTimeout)
			})
			return httptest.NewServer(mux)
		},
	}
	for testName, testServer := range testCases {
		t.Run(testName, func(t *testing.T) {
			testServer := testServer()
			defer testServer.Close()
			testConfig := &harbor.ClientSetConfig{
				URL: testServer.URL,
			}
			testHarborClientSet, _ := harbor.NewClientSet(testConfig)
			api.Clients.Harbor = testHarborClientSet
			err := CreateHarborProjectForTool(&api, "dummy-tool-name")
			if err == nil {
				t.Fatalf("I was expecting an error, got: %s", err)
			}
		})
	}
}

func TestCreateHarborProjectForToolReturnsNilIfProjectWasCreatedOrAlreadyExists(t *testing.T) {
	api := BuildsApi{
		Clients: Clients{},
		Config:  Config{},
	}

	testCases := map[string]func() *httptest.Server{
		"StatusCreated": func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				rw.WriteHeader(http.StatusCreated)
			})
			return httptest.NewServer(mux)
		},
		"StatusConflict": func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusConflict)
				_, _ = rw.Write([]byte(fmt.Sprintf(`{"errors":[{ "code": "%d", "message": "dummy error" }]}`, http.StatusConflict)))
			})
			return httptest.NewServer(mux)
		},
	}

	for testName, testServer := range testCases {
		t.Run(testName, func(t *testing.T) {
			testServer := testServer()
			defer testServer.Close()
			testConfig := &harbor.ClientSetConfig{
				URL: testServer.URL,
			}
			testHarborClientSet, _ := harbor.NewClientSet(testConfig)
			api.Clients.Harbor = testHarborClientSet
			err := CreateHarborProjectForTool(&api, "dummy-tool-name")
			if err != nil {
				t.Fatalf("I was not expecting an error, got: %s", err)
			}
		})
	}
}

func TestGetPipelineRunsReturnsErrorIfApiReturnsError(t *testing.T) {
	mockTekton := tektonFake.Clientset{}
	mockTekton.PrependReactor("list", "pipelineruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, fmt.Errorf("Dummy error!")
	})
	clients := Clients{
		Tekton: &mockTekton,
	}

	_, err := getPipelineRuns(&clients, "dummy-namespace", v1.ListOptions{})

	if err == nil {
		t.Fatalf("I was expecting an error, got: %s", err)
	}

}

func TestGetPipelineRunsReturnsSortedArrayOfPipelineRuns(t *testing.T) {
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				{
					ObjectMeta: v1.ObjectMeta{
						Name:              "one",
						Namespace:         "dummy-namespace",
						CreationTimestamp: v1.Time{Time: time.Now().Add(-1 * time.Hour)},
					},
				},
				{
					ObjectMeta: v1.ObjectMeta{
						Name:              "two",
						Namespace:         "dummy-namespace",
						CreationTimestamp: v1.Time{Time: time.Now()},
					},
				},
			},
		},
	)
	clients := Clients{
		Tekton: mockTekton,
	}

	pipelineRuns, err := getPipelineRuns(&clients, "dummy-namespace", v1.ListOptions{})

	if err != nil {
		t.Fatalf("I was not expecting an error, got: %s", err)
	}

	if len(pipelineRuns) != 2 {
		t.Fatalf("I was expecting 2 pipeline run, got: %d", len(pipelineRuns))
	}

	if pipelineRuns[0].Name != "two" {
		t.Fatalf("I was expecting the first pipeline run to be 'two', got: %s", pipelineRuns[0].Name)
	}

}

func TestCleanupOldPipelineRuns(t *testing.T) {
	toolName := "test-user"
	harborHost := "harbor.local"
	cancelledStatus := knative.Status{Conditions: knative.Conditions{{Reason: "Cancelled", Status: "False"}}}
	failedStatus := knative.Status{Conditions: knative.Conditions{{Reason: "Failed", Status: "False"}}}
	failedCreateRunStatus := knative.Status{Conditions: knative.Conditions{{Reason: "CreateRunFailed", Status: "False"}}}
	runningStatus := knative.Status{Conditions: knative.Conditions{{Reason: "Running", Status: "Unknown"}}}
	succeededStatus := knative.Status{Conditions: knative.Conditions{{Reason: "Succeeded", Status: "True"}}}
	timedoutStatus := knative.Status{Conditions: knative.Conditions{{Reason: "PipelineRunTimeout", Status: "False"}}}
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				getFakePipelineRun("pipelinerun-cancelled", toolName, "image-1", &cancelledStatus, 0),
				getFakePipelineRun("pipelinerun-failed1", toolName, "image-1", &failedStatus, 1),
				getFakePipelineRun("pipelinerun-failed2", toolName, "image-1", &failedCreateRunStatus, 2),
				getFakePipelineRun("pipelinerun-running1", toolName, "image-1", &runningStatus, 3),
				getFakePipelineRun("pipelinerun-running2", toolName, "image-1", &runningStatus, 4),
				getFakePipelineRun("pipelinerun-running3", toolName, "image-1", &runningStatus, 5),
				getFakePipelineRun("pipelinerun-succeeded1", toolName, "image-1", &succeededStatus, 6),
				getFakePipelineRun("pipelinerun-succeeded2", toolName, "image-1", &succeededStatus, 7),
				getFakePipelineRun("pipelinerun-timedout", toolName, "image-1", &timedoutStatus, 8),

				getFakePipelineRun("pipelinerun-running-image2", toolName, "image-2", &runningStatus, 0),
				getFakePipelineRun("pipelinerun-succeeded1-image2", toolName, "image-2", &succeededStatus, 1),
				getFakePipelineRun("pipelinerun-succeeded2-image2", toolName, "image-2", &succeededStatus, 2),
				getFakePipelineRun("pipelinerun-timedout-image2", toolName, "image-2", &timedoutStatus, 3),
				getFakePipelineRun("pipelinerun-failed1-image2", toolName, "image-2", &failedCreateRunStatus, 4),
				getFakePipelineRun("pipelinerun-failed2-image2", toolName, "image-2", &failedCreateRunStatus, 5),
			},
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			OkToKeep:          1,
			FailedToKeep:      2,
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
			HarborRepository:  harborHost,
		},
	}

	expectedPipelineRunNames := map[string]bool{
		"pipelinerun-succeeded2":        true,
		"pipelinerun-failed2":           true,
		"pipelinerun-timedout":          true,
		"pipelinerun-running1":          true,
		"pipelinerun-running2":          true,
		"pipelinerun-running3":          true,
		"pipelinerun-succeeded2-image2": true,
		"pipelinerun-running-image2":    true,
		"pipelinerun-failed1-image2":    true,
		"pipelinerun-failed2-image2":    true,
	}

	errors := cleanupOldPipelineRuns(
		&api.Clients, "dummy-namespace", toolName, api.Config.OkToKeep, api.Config.FailedToKeep, api.Config.HarborRepository,
	)

	if len(errors) > 0 {
		t.Fatalf("Got errors deleting old pipeline runs: %v", errors)
	}

	pipelineRuns, err := api.Clients.Tekton.TektonV1().PipelineRuns("dummy-namespace").List(
		context.TODO(),
		v1.ListOptions{},
	)

	if err != nil {
		t.Fatalf("I was not expecting an error, got: %s", err)
	}

	if len(pipelineRuns.Items) != len(expectedPipelineRunNames) {
		t.Fatalf(
			"I was expecting %d pipeline run, got: %d",
			len(expectedPipelineRunNames),
			len(pipelineRuns.Items),
		)
	}

	for _, pipelineRun := range pipelineRuns.Items {
		if _, found := expectedPipelineRunNames[pipelineRun.Name]; !found {
			t.Fatalf("Pipeline run %s should have been cleaned up but it was not", pipelineRun.Name)
		}
	}

}

func TestStreamLogsForContainerForIncompleteLogLines(t *testing.T) {
	container := "dummy-container"
	testLogs := [][]string{
		{
			"2001-00-00T00:00:00.000000000Z log message 1",
			"log message 2\n2002-00-00T00:00:00.000000000Z log message 3",
			"log message 4\n2003-00-00T00:00:00.000000000Z",
			"\n2004-00-00T00:00:00.000000000Z log message 5\n2005-00-00T00:00:00.000000000Z log message 6",
			"log message 7\n2006-00-00T00:00:00.000000000Z log message 8\n2007-00-00T00:00:00.000000000Z",
			"\n2008-00-00T00:00:00.000000000Z log message 9\n2009-00-00T00:00:00.000000000Z log message 10\n2010-00-00T00:00:00.000000000Z",
			"\n2011-00-00T00:00:00.000000000Z log message 11\n2012-00-00T00:00:00.000000000Z",
			" log message 12\n",
			"2013-00-00T00:00:00.000000000Z log message 13\n",
			"2014-00-00T00:00:00.000000000Z log message 14\n",
			"2015-00-00T00:00:00.000000000Z log message 15",
			"log message 16\n",
			"log message 17",
		},
		{
			"2001-00-00T00:00:00.000000000Z log message 1\n",
			"2002-00-00T00:00:00.000000000Z log message 2\n",
			"2003-00-00T00:00:00.000000000Z log message 3\n",
			"2004-00-00T00:00:00.000000000Z log message 4\n",
			"2005-00-00T00:00:00.000000000Z log message 5\n",
			"2006-00-00T00:00:00.000000000Z log message 6\n",
			"2007-00-00T00:00:00.000000000Z log message 7\n",
		},
	}
	expectedTestResults := [][]string{
		{
			fmt.Sprintf("[%s] 2001-00-00T00:00:00.000000000Z log message 1log message 2", container),
			fmt.Sprintf("[%s] 2002-00-00T00:00:00.000000000Z log message 3log message 4", container),
			fmt.Sprintf("[%s] 2003-00-00T00:00:00.000000000Z", container),
			fmt.Sprintf("[%s] 2004-00-00T00:00:00.000000000Z log message 5", container),
			fmt.Sprintf("[%s] 2005-00-00T00:00:00.000000000Z log message 6log message 7", container),
			fmt.Sprintf("[%s] 2006-00-00T00:00:00.000000000Z log message 8", container),
			fmt.Sprintf("[%s] 2007-00-00T00:00:00.000000000Z", container),
			fmt.Sprintf("[%s] 2008-00-00T00:00:00.000000000Z log message 9", container),
			fmt.Sprintf("[%s] 2009-00-00T00:00:00.000000000Z log message 10", container),
			fmt.Sprintf("[%s] 2010-00-00T00:00:00.000000000Z", container),
			fmt.Sprintf("[%s] 2011-00-00T00:00:00.000000000Z log message 11", container),
			fmt.Sprintf("[%s] 2012-00-00T00:00:00.000000000Z log message 12", container),
			fmt.Sprintf("[%s] 2013-00-00T00:00:00.000000000Z log message 13", container),
			fmt.Sprintf("[%s] 2014-00-00T00:00:00.000000000Z log message 14", container),
			fmt.Sprintf("[%s] 2015-00-00T00:00:00.000000000Z log message 15log message 16", container),
			fmt.Sprintf("[%s] log message 17", container),
		},
		{
			fmt.Sprintf("[%s] 2001-00-00T00:00:00.000000000Z log message 1", container),
			fmt.Sprintf("[%s] 2002-00-00T00:00:00.000000000Z log message 2", container),
			fmt.Sprintf("[%s] 2003-00-00T00:00:00.000000000Z log message 3", container),
			fmt.Sprintf("[%s] 2004-00-00T00:00:00.000000000Z log message 4", container),
			fmt.Sprintf("[%s] 2005-00-00T00:00:00.000000000Z log message 5", container),
			fmt.Sprintf("[%s] 2006-00-00T00:00:00.000000000Z log message 6", container),
			fmt.Sprintf("[%s] 2007-00-00T00:00:00.000000000Z log message 7", container),
		},
	}
	for testIndex := range testLogs {
		reader, writer := io.Pipe()
		go func() {
			for _, line := range testLogs[testIndex] {
				_, _ = writer.Write([]byte(line))
				time.Sleep(10 * time.Millisecond) // simulate delay between log lines
			}
			writer.Close()
		}()
		logs := map[string]io.ReadCloser{
			container: reader,
		}
		buffers := map[string][]byte{
			container: make([]byte, 1024),
		}

		ctx, rec := getContextWithRequest("GET", "/fakurl", nil)

		err := StreamLogsForContainer(*ctx, container, logs, buffers)

		if err != nil {
			t.Fatalf("Unexpected error: %s", err)
		}

		gottenLogLines := make([]gen.BuildLog, 0)
		lines := strings.Split(rec.Body.String(), "\n")
		for _, logStr := range lines[:len(lines)-1] {
			var log *gen.BuildLog
			err := json.Unmarshal([]byte(logStr), &log)
			if err != nil {
				t.Fatalf("Unexpected error: %s", err)
			}
			gottenLogLines = append(gottenLogLines, *log)
		}

		expectedLogLines := make([]gen.BuildLog, 0)
		for _, logStr := range expectedTestResults[testIndex] {
			logLine := fmt.Sprint(logStr)
			expectedLogLines = append(expectedLogLines, gen.BuildLog{Line: &logLine})
		}

		if len(gottenLogLines) != len(expectedLogLines) {
			t.Fatalf("I was expecting %d lines of log, got: %d", len(expectedLogLines), len(gottenLogLines))
		}
		for index := range expectedLogLines {
			if *expectedLogLines[index].Line != *gottenLogLines[index].Line {
				t.Fatalf("I was expecting:\n%v\nBut got:\n%v", *expectedLogLines[index].Line, *gottenLogLines[index].Line)
			}
		}
	}
}

func TestStreamAfterPipelineRunStartedDoesNotWaitIfFollowFalse(t *testing.T) {
	follow := false
	expectedDelay := 0 * time.Second // no delay
	waitTimeout := 3 * time.Second
	buildId := fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix)

	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				{
					ObjectMeta: v1.ObjectMeta{
						Name: buildId, Namespace: BuildNamespace,
					},
					Status: tektonPipelineV1.PipelineRunStatus{
						PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
							StartTime: nil, // set "pipelineRun not yet started" error
						},
					},
				},
			},
		},
	)
	api := BuildsApi{Clients: Clients{Tekton: mockTekton}}

	var ctx echo.Context
	listoptions := v1.ListOptions{FieldSelector: fmt.Sprintf("metadata.name=%s", buildId)}
	start := time.Now()
	err := StreamAfterPipelineRunStarted(ctx, &api.Clients, BuildNamespace, follow, listoptions, waitTimeout)
	elapsed := time.Since(start).Round(time.Second)

	if err == nil {
		t.Fatalf("expected error. got: %s", err)
	}
	if !strings.Contains(err.Error(), PipelineRunNotStartedErrorStr) {
		t.Fatalf("expected error to contain '%s'. got: %s", PipelineRunNotStartedErrorStr, err)
	}
	// each loop in StreamAfterPipelineRunStarted has a 1s wait time so using seconds to measure elapsed time is fine
	if elapsed > expectedDelay {
		t.Fatalf("expected elapsed time to be less than 0s. got: %s", elapsed)
	}
}

func TestStreamAfterPipelineRunStartedDoesNotWaitIfNoError(t *testing.T) {

	follow := true
	expectedDelay := 0 * time.Second // no delay
	waitTimeout := 3 * time.Second
	buildId := fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix)
	podName := "dummy-pod"
	taskName := "task-run-one"

	fakePipelineRuns := tektonPipelineV1.PipelineRunList{
		Items: []tektonPipelineV1.PipelineRun{
			{
				ObjectMeta: v1.ObjectMeta{
					Name: buildId, Namespace: BuildNamespace,
				},
				Status: tektonPipelineV1.PipelineRunStatus{
					PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
						StartTime: &v1.Time{Time: time.Now()}, // clear "pipelineRun not yet started" error
						ChildReferences: []tektonPipelineV1.ChildStatusReference{
							{
								TypeMeta: k8sRuntime.TypeMeta{Kind: "TaskRun"},
								Name:     taskName,
							},
						},
					},
				},
			},
		},
	}
	fakeTaskRuns := map[string]*tektonPipelineV1.TaskRun{
		taskName: {
			Status: tektonPipelineV1.TaskRunStatus{
				TaskRunStatusFields: tektonPipelineV1.TaskRunStatusFields{
					PodName: podName,
				},
			},
		},
	}
	mockTekton := tektonFake.NewSimpleClientset()
	mockTekton.PrependReactor("list", "pipelineruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, &fakePipelineRuns, nil
	})
	mockTekton.PrependReactor("get", "taskruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		getAction := action.(k8sTesting.GetAction)
		taskRun, ok := fakeTaskRuns[getAction.GetName()]
		if !ok {
			return true, nil, fmt.Errorf("Unable to find fake task-run %s, I only have %v", getAction.GetName(), fakeTaskRuns)
		}
		return true, taskRun, nil
	})

	dummyPod := k8sRuntime.Object(&corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name:      podName,
			Namespace: BuildNamespace,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "dummy-container"}},
		},
	})
	mockK8s := k8sFake.NewSimpleClientset()
	// clear all handled errors
	mockK8s.PrependReactor("get", "pods", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, dummyPod, nil
	})
	mockK8s.PrependReactor("get", "pods/logs", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, nil
	})

	api := BuildsApi{Clients: Clients{Tekton: mockTekton, K8s: mockK8s}}

	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/fakeurl", nil)
	ctx := e.NewContext(req, rec)
	listOptions := v1.ListOptions{FieldSelector: fmt.Sprintf("metadata.name=%s", buildId)}
	start := time.Now()

	err := StreamAfterPipelineRunStarted(ctx, &api.Clients, BuildNamespace, follow, listOptions, waitTimeout)
	if err != nil {
		t.Fatalf("expected error to be nil, got: %s", err)
	}

	logsRequested := false
	for _, action := range mockK8s.Actions() {
		if action.GetSubresource() == "log" {
			logsRequested = true
			if !action.(k8sTesting.GenericAction).GetValue().(*corev1.PodLogOptions).Follow {
				t.Errorf("Expected the pod logs to be followed")
			}
		}
	}
	if !logsRequested {
		t.Fatalf("Expected the pod logs to be requested")
	}

	elapsed := time.Since(start).Round(time.Second)
	// each loop in StreamAfterPipelineRunStarted has a 1s wait time so using seconds to measure elapsed time is fine
	if elapsed > expectedDelay {
		t.Fatalf("expected elapsed time to be less than 0s. got: %s", elapsed)
	}
}

func TestStreamAfterPipelineRunStartedReturnsErrorIfNotHandledError(t *testing.T) {
	follow := true
	expectedDelay := 0 * time.Second // no delay
	waitTimeout := 3 * time.Second
	buildId := fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix)
	unhandledError := "unhandled error"
	taskName := "task-run-one"

	fakePipelineRuns := tektonPipelineV1.PipelineRunList{
		Items: []tektonPipelineV1.PipelineRun{
			{
				ObjectMeta: v1.ObjectMeta{
					Name: buildId, Namespace: BuildNamespace,
				},
				Status: tektonPipelineV1.PipelineRunStatus{
					PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
						StartTime: &v1.Time{Time: time.Now()},
						ChildReferences: []tektonPipelineV1.ChildStatusReference{
							{
								TypeMeta: k8sRuntime.TypeMeta{Kind: "TaskRun"},
								Name:     taskName,
							},
						},
					},
				},
			},
		},
	}
	fakeTaskRuns := map[string]*tektonPipelineV1.TaskRun{
		taskName: {
			Status: tektonPipelineV1.TaskRunStatus{
				TaskRunStatusFields: tektonPipelineV1.TaskRunStatusFields{
					PodName: "",
				},
			},
		},
	}
	mockTekton := tektonFake.NewSimpleClientset()
	mockTekton.PrependReactor("list", "pipelineruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, &fakePipelineRuns, nil
	})
	mockTekton.PrependReactor("get", "taskruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		getAction := action.(k8sTesting.GetAction)
		taskRun, ok := fakeTaskRuns[getAction.GetName()]
		if !ok {
			return true, nil, fmt.Errorf("Unable to find fake task-run %s, I only have %v", getAction.GetName(), fakeTaskRuns)
		}
		return true, taskRun, nil
	})

	mockK8s := k8sFake.NewSimpleClientset()
	// set unhandled error
	mockK8s.PrependReactor("get", "pods", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, fmt.Errorf("%s", unhandledError)
	})

	api := BuildsApi{Clients: Clients{Tekton: mockTekton, K8s: mockK8s}}

	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/fakeurl", nil)
	ctx := e.NewContext(req, rec)
	listoptions := v1.ListOptions{FieldSelector: fmt.Sprintf("metadata.name=%s", buildId)}
	start := time.Now()
	err := StreamAfterPipelineRunStarted(ctx, &api.Clients, BuildNamespace, follow, listoptions, waitTimeout)
	elapsed := time.Since(start).Round(time.Second)

	if err == nil {
		t.Fatalf("expected error to be %s. got: %s", unhandledError, err)
	}
	// each loop in StreamAfterPipelineRunStarted has a 1s wait time so using seconds to measure elapsed time is fine
	if elapsed > expectedDelay {
		t.Fatalf("expected elapsed time to be less than 0s. got: %s", elapsed)
	}
}

func TestStreamAfterPipelineRunStartedReturnErrorIfWaitTimeoutExceeded(t *testing.T) {
	follow := true
	waitTimeout := 3 * time.Second
	buildId := fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix)

	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				{
					ObjectMeta: v1.ObjectMeta{
						Name: buildId, Namespace: BuildNamespace,
					},
					Status: tektonPipelineV1.PipelineRunStatus{
						PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
							StartTime: nil, // set "pipelineRun not yet started" error
						},
					},
				},
			},
		},
	)

	api := BuildsApi{Clients: Clients{Tekton: mockTekton}}
	var ctx echo.Context
	listoptions := v1.ListOptions{FieldSelector: fmt.Sprintf("metadata.name=%s", buildId)}
	start := time.Now()
	err := StreamAfterPipelineRunStarted(ctx, &api.Clients, BuildNamespace, follow, listoptions, waitTimeout)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected error to be %s. got: %s", PipelineRunNotStartedErrorStr, err)
	}
	if elapsed <= waitTimeout {
		t.Fatalf("expected elapsed time to be > %s. got: %s", waitTimeout, elapsed)
	}
}

func TestStreamAfterPipelineRunStartedWaitsForTimeDelay(t *testing.T) {
	follow := true
	waitDelay := 2 * time.Second
	waitTimeout := 4 * time.Second
	podName := "dummy-pod"
	buildId := fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix)

	pipelineRun := &tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{
			Name:      buildId,
			Namespace: BuildNamespace,
		},
		Status: tektonPipelineV1.PipelineRunStatus{
			PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
				StartTime: &v1.Time{Time: time.Now()}, // clear "pipelineRun not yet started" error
				ChildReferences: []tektonPipelineV1.ChildStatusReference{
					{
						TypeMeta: k8sRuntime.TypeMeta{Kind: "TaskRun"},
						Name:     "silly-taskrun",
					},
				},
			},
		},
	}
	fakeTaskRun := tektonPipelineV1.TaskRun{
		Status: tektonPipelineV1.TaskRunStatus{
			TaskRunStatusFields: tektonPipelineV1.TaskRunStatusFields{
				PodName: podName,
			},
		},
	}
	dummyPod := k8sRuntime.Object(&corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name:      podName,
			Namespace: BuildNamespace,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "dummy-container"}},
		},
	})

	mockK8s := k8sFake.NewSimpleClientset()
	mockTekton := tektonFake.NewSimpleClientset()
	pipelineRun, err := mockTekton.TektonV1().PipelineRuns(BuildNamespace).Create(context.Background(), pipelineRun, v1.CreateOptions{})
	if err != nil {
		t.Fatalf("Unexpected error: %s", err)
	}
	mockTekton.PrependReactor("get", "taskruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		getAction := action.(k8sTesting.GetAction)
		if getAction.GetName() == "silly-taskrun" {
			return true, &fakeTaskRun, nil
		}
		return false, nil, fmt.Errorf("Unexpected call to get taskruns with taskrun: %s", getAction.GetName())
	})

	// set all handled errors
	pipelineRun.Status.StartTime = nil
	mockK8s.PrependReactor("get", "pods", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, fmt.Errorf("resource name may not be empty")
	})
	mockK8s.PrependReactor("get", "pods/logs", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, fmt.Errorf("PodInitializing")
	})

	go func() { // clear all handled errors after waitDelay
		time.Sleep(waitDelay)

		pipelineRun.Status.StartTime = &v1.Time{Time: time.Now()}
		_, _ = mockTekton.TektonV1().PipelineRuns(BuildNamespace).Update(context.Background(), pipelineRun, v1.UpdateOptions{})
		mockK8s.PrependReactor("get", "pods", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, dummyPod, nil
		})
		mockK8s.PrependReactor("get", "pods/logs", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, nil, nil
		})
	}()

	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/fakeurl", nil)
	ctx := e.NewContext(req, rec)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
			K8s:    mockK8s,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	listoptions := v1.ListOptions{FieldSelector: fmt.Sprintf("metadata.name=%s", buildId)}
	start := time.Now()
	err = StreamAfterPipelineRunStarted(ctx, &api.Clients, BuildNamespace, follow, listoptions, waitTimeout)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("expected error to be nil. got: %s", err)
	}
	// elapsed time should be greater than waitDelay but less than waitTimeout
	if elapsed < waitDelay || elapsed > waitTimeout {
		t.Fatalf("expected elapsed time to be between %s and %s. got: %s", waitDelay, waitTimeout, elapsed)
	}
}

func TestLogsReturnsErrorIfNotAllowed(t *testing.T) {
	api := BuildsApi{}

	code, _ := Logs(
		nil,
		&api,
		"dummy-build-id",
		"dummy-tool-name",
		true,
	)

	if code != 401 {
		t.Fatalf("I was expecting a 401 response, got: %d", code)
	}

}

func TestLogsReturnsNotFoundIfNoBuildsThere(t *testing.T) {
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: make([]tektonPipelineV1.PipelineRun, 0),
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, _ := Logs(
		nil,
		&api,
		fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix),
		"dummy-tool",
		true,
	)

	if code != 404 {
		t.Fatalf("I was expecting a 404 response, got: %d", code)
	}

}

// This behavior happens when the cluster has no runs at all
func TestLogsReturnsNotFoundIfApiReturnsError(t *testing.T) {
	mockTekton := tektonFake.Clientset{}
	mockTekton.PrependReactor("list", "pipelineruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, fmt.Errorf("Dummy error!")
	})
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, _ := Logs(
		nil,
		&api,
		fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix),
		"dummy-tool",
		true,
	)

	if code != 404 {
		t.Fatalf("I was expecting a 404 response, got: %d", code)
	}

}

func TestLogsReturnsNotFoundIfApiReturnsMoreThanOneRun(t *testing.T) {
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				{ObjectMeta: v1.ObjectMeta{Name: "one"}},
				{ObjectMeta: v1.ObjectMeta{Name: "two"}},
			},
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, _ := Logs(
		nil,
		&api,
		fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix),
		"dummy-tool",
		true,
	)

	if code != 404 {
		t.Fatalf("I was expecting a 404 response, got: %d", code)
	}

}

func TestLogsXAccelBufferHeaderValue(t *testing.T) {
	var testCases = []bool{true, false}
	for _, follow := range testCases {
		t.Run(fmt.Sprintf("follow=%t", follow), func(t *testing.T) {
			buildName := "dummybuild"
			params := gen.LogsParams{
				Follow: &follow,
			}
			e := echo.New()
			request := httptest.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:8080/v1/build/logs/%s?follow=%t", buildName, follow), nil)
			request.Header.Set("Ssl-Client-Subject-Dn", "O=toolforge,CN=dummyuser")
			recorder := httptest.NewRecorder()
			ctx := UserContext{
				Context: e.NewContext(request, recorder),
				User:    "dummyuser",
			}
			mockTekton := tektonFake.NewSimpleClientset()
			mockK8s := k8sFake.NewSimpleClientset()
			api := BuildsApi{
				Clients: Clients{
					Tekton: mockTekton,
					K8s:    mockK8s,
				},
				Config: Config{
					BuildIdPrefix:     BuildIdPrefix,
					BuildNamespace:    BuildNamespace,
					MaxParallelBuilds: 1,
				},
			}
			_ = api.Logs(ctx, ctx.User, buildName, params)

			if follow && recorder.Header().Get("X-Accel-Buffering") != "no" {
				t.Fatalf("X-Accel-Buffering header should be set to 'no' when follow is true")
			}
			if !follow && recorder.Header().Get("X-Accel-Buffering") != "" {
				t.Fatalf("X-Accel-Buffering header should not be set when follow is false")
			}
		})
	}
}

func TestLogsReturnsAllLogsConcatenated(t *testing.T) {
	podName := "dummy-pod"
	taskName := "task-run-one"
	// avoid the object from being collected
	fakePipelineRunList := tektonPipelineV1.PipelineRunList{
		Items: []tektonPipelineV1.PipelineRun{
			{
				Status: tektonPipelineV1.PipelineRunStatus{
					PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
						StartTime: &v1.Time{Time: time.Now()},
						ChildReferences: []tektonPipelineV1.ChildStatusReference{
							{
								TypeMeta: k8sRuntime.TypeMeta{Kind: "TaskRun"},
								Name:     taskName,
							},
						},
					},
				},
			},
		},
	}
	fakeTaskRun := tektonPipelineV1.TaskRun{
		Status: tektonPipelineV1.TaskRunStatus{
			TaskRunStatusFields: tektonPipelineV1.TaskRunStatusFields{
				PodName: podName,
			},
		},
	}
	mockTekton := tektonFake.Clientset{}
	mockK8s := *k8sFake.NewSimpleClientset(
		k8sRuntime.Object(&corev1.Pod{
			ObjectMeta: v1.ObjectMeta{
				Name:      podName,
				Namespace: BuildNamespace,
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "place-tools"},
					{Name: "step-init"},
					{Name: "place-scripts"},
					{Name: "step-clone"},
					{Name: "step-prepare"},
					{Name: "step-copy-stack-toml"},
					{Name: "step-detect"},
					{Name: "step-inject-buildpacks"},
					{Name: "step-analyze"},
					{Name: "step-restore"},
					{Name: "step-build"},
					{Name: "step-fix-permissions"},
					{Name: "step-export"},
					{Name: "step-results"},
				},
			},
		}),
	)

	mockTekton.PrependReactor(
		"list",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, &fakePipelineRunList, nil
		},
	)
	mockTekton.PrependReactor(
		"get",
		"taskruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			if action.(k8sTesting.GetAction).GetName() == taskName {
				return true, &fakeTaskRun, nil
			}
			return false, nil, fmt.Errorf("Unexpected call to git taskruns with action: %v", action)
		},
	)
	// The mocking of getLogs always returns one line "fake logs", it's hardcoded in the fake upstream
	// that's why we return `nil` as the return value does not matter
	mockK8s.PrependReactor("get", "pods/logs", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, fmt.Errorf("no reaction implemented for verb:get resource:pods/log")
	})
	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/fakeurl", nil)
	ctx := e.NewContext(req, rec)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			K8s:    &mockK8s,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, _ := Logs(
		ctx,
		&api,
		fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix),
		"dummy-tool",
		false,
	)

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}

	// We get one line per getLogs fake call (hardcoded upstream)
	expectedLines := make([]gen.BuildLog, 0)
	containers, _ := getContainersFromPod(&api.Clients, podName, BuildNamespace)
	for _, container := range containers {
		logLine := fmt.Sprintf("[%s] fake logs", container)
		expectedLines = append(expectedLines, gen.BuildLog{Line: &logLine})
	}

	gottenLines := make([]gen.BuildLog, 0)
	lines := strings.Split(rec.Body.String(), "\n")
	for _, logStr := range lines[:len(lines)-1] {
		var log *gen.BuildLog
		err := json.Unmarshal([]byte(logStr), &log)
		if err != nil {
			t.Fatalf("Unexpected error: %s", err)
		}
		gottenLines = append(gottenLines, *log)
	}

	if len(gottenLines) != len(expectedLines) {
		t.Fatalf("I was expecting %d lines of log, got: %d", len(expectedLines), len(gottenLines))
	}

	for index, expectedLine := range expectedLines {
		if *expectedLine.Line != *gottenLines[index].Line {
			t.Fatalf("I was expecting:\n%v\nBut got:\n%v", *expectedLine.Line, *gottenLines[index].Line)
		}
	}
}

func TestStartReturnsInternalServerErrorOnException(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testConfig)

	fakeEmptyPipelineRuns := tektonPipelineV1.PipelineRunList{
		Items:    []tektonPipelineV1.PipelineRun{},
		TypeMeta: v1.TypeMeta{},
		ListMeta: v1.ListMeta{},
	}
	mockTekton := tektonFake.Clientset{}
	mockTekton.PrependReactor(
		"list",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, &fakeEmptyPipelineRuns, nil
		},
	)
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, nil, fmt.Errorf("Dummy error")
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:  testServer.URL,
			Builder:           "dummy-builder",
			Runner:            "dummy-runner",
			OkToKeep:          1,
			FailedToKeep:      2,
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	origRunCommand := gitLsRemote
	defer func() { gitLsRemote = origRunCommand }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return "1234567890abcdef1234567890abcdef12345678\tHEAD", nil
	}

	code, _ := Start(
		&api,
		"https://example.org/dummy-source-url",
		"dummy-ref",
		"dummy-image-name",
		"dummy-tool",
		nil,
		false,
		false,
	)

	if code != 500 {
		t.Fatalf("I was expecting a 500 response, got: %d", code)
	}
}

func TestStartReturnsInternalServerErrorIfCreateHarborProjectForToolReturnsError(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(rw, `{"errors":[{ "code": %d, "message": "dummy error" }]}`, http.StatusUnauthorized)
	}))
	defer testServer.Close()
	testConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testConfig)

	api := BuildsApi{
		Clients: Clients{
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:  testServer.URL,
			MaxParallelBuilds: 1,
		},
	}
	origRunCommand := gitLsRemote
	defer func() { gitLsRemote = origRunCommand }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return "1234567890abcdef1234567890abcdef12345678\tHEAD", nil
	}

	code, _ := Start(
		&api,
		"https://example.org/dummy-source-url",
		"dummy-ref",
		"dummy-image-name",
		"dummy-tool",
		nil,
		false,
		false,
	)

	if code != 503 {
		t.Fatalf("I was expecting a 503 response, got: %d", code)
	}
}

func TestStartReturnsBadRequestErrorIfBadNamedEnvvarsPassed(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testConfig)

	mockTekton := tektonFake.Clientset{}
	expectedName := "new-pipelinerun"
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: expectedName},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			createdRun := action.(k8sTesting.CreateAction).GetObject().(*tektonPipelineV1.PipelineRun)
			if createdRun.Annotations[useLatestVersionsAnnotation] != "false" {
				t.Errorf("Expected use-latest-versions annotation to be false, got %q", createdRun.Annotations[useLatestVersionsAnnotation])
			}
			if createdRun.Annotations[useDeprecatedVersionsAnnotation] != "false" {
				t.Errorf("Expected use-deprecated-versions annotation to be false, got %q", createdRun.Annotations[useDeprecatedVersionsAnnotation])
			}
			return true, &fakePipelineRun, nil
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:  testServer.URL,
			Builder:           "dummy-builder",
			Runner:            "dummy-runner",
			OkToKeep:          1,
			FailedToKeep:      2,
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	envvars := map[string]string{
		"12_bad_name": "silly value",
	}
	origRunCommand := gitLsRemote
	defer func() { gitLsRemote = origRunCommand }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return "1234567890abcdef1234567890abcdef12345678\tHEAD", nil
	}

	code, _ := Start(
		&api,
		"https://example.org/dummy-source-url",
		"dummy-ref",
		"dummy-image-name",
		"dummy-tool",
		envvars,
		false,
		false,
	)

	if code != 400 {
		t.Fatalf("I was expecting a 400 response, got: %d", code)
	}
}

func TestStartReturnsBadRequestErrorIfBadSourceUrlPassed(t *testing.T) {
	// We don't want these because they'd make git read a path, an option, or an "ext::" transport that runs a program.
	badSourceURLs := []string{
		"--upload-pack=/tmp/some-program",
		"ext::some-helper",
		"file:///etc/passwd",
		"ssh://git@example.org/repo",
		"/etc/passwd",
		"",
	}
	for _, sourceURL := range badSourceURLs {
		code, _ := Start(
			&BuildsApi{},
			sourceURL,
			"dummy-ref",
			"dummy-image-name",
			"dummy-tool",
			nil,
			false,
			false,
		)
		if code != 400 {
			t.Fatalf("I was expecting a 400 response for %q, got: %d", sourceURL, code)
		}
	}
}

func TestStartReturnsBadRequestErrorIfRefCannotBeResolved(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testHarborConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testHarborConfig)

	mockTekton := tektonFake.Clientset{}
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:  testServer.URL,
			Builder:           "dummy-builder",
			Runner:            "dummy-runner",
			OkToKeep:          1,
			FailedToKeep:      2,
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	origGitLsRemote := gitLsRemote
	defer func() { gitLsRemote = origGitLsRemote }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return "", fmt.Errorf("unable to resolve ref %s from %s", ref, sourceURL)
	}

	code, _ := Start(
		&api,
		"https://example.org/dummy-source-url",
		"dummy-ref",
		"dummy-image-name",
		"dummy-tool",
		nil,
		false,
		false,
	)

	if code != 400 {
		t.Fatalf("I was expecting a 400 response, got: %d", code)
	}
}

func TestGitLsRemoteArgsPutsEndOfOptionsBeforeTheValues(t *testing.T) {
	// It's important we test this "--end-of-options", because that's how we tell git that
	// everything else that comes after should be read as argument, not option.
	args := gitLsRemoteArgs("https://github.com/user/repo", "--upload-pack=/tmp/some-program")

	if len(args) < 2 || args[1] != "--end-of-options" {
		t.Fatalf("Expected --end-of-options before the values, got %v", args)
	}
}

func TestResolveRefCommitHash(t *testing.T) {
	sha1 := "1234567890abcdef1234567890abcdef12345678"
	sha1Upper := "1234567890ABCDEF1234567890ABCDEF12345678"
	sha256 := "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	headCommit := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	t.Run("accepts 40-char SHA-1 commit hash", func(t *testing.T) {
		origGitLsRemote := gitLsRemote
		defer func() { gitLsRemote = origGitLsRemote }()
		var calledRef string
		gitLsRemote = func(sourceURL string, ref string) (string, error) {
			calledRef = ref
			return fmt.Sprintf("%s\tHEAD", headCommit), nil
		}

		resolved, err := resolveRef("https://example.org/repo.git", sha1)
		if err != nil {
			t.Fatalf("Expected no error, got: %v", err)
		}
		if calledRef != "HEAD" {
			t.Errorf("Expected gitLsRemote to verify repo with HEAD, got %q", calledRef)
		}
		if resolved != sha1 {
			t.Errorf("Expected resolved ref %q, got %q", sha1, resolved)
		}
	})

	t.Run("normalizes uppercase commit hash to lowercase", func(t *testing.T) {
		origGitLsRemote := gitLsRemote
		defer func() { gitLsRemote = origGitLsRemote }()
		gitLsRemote = func(sourceURL string, ref string) (string, error) {
			return fmt.Sprintf("%s\tHEAD", headCommit), nil
		}

		resolved, err := resolveRef("https://example.org/repo.git", sha1Upper)
		if err != nil {
			t.Fatalf("Expected no error, got: %v", err)
		}
		if resolved != sha1 {
			t.Errorf("Expected resolved ref %q, got %q", sha1, resolved)
		}
	})

	t.Run("accepts 64-char SHA-256 commit hash", func(t *testing.T) {
		origGitLsRemote := gitLsRemote
		defer func() { gitLsRemote = origGitLsRemote }()
		gitLsRemote = func(sourceURL string, ref string) (string, error) {
			return fmt.Sprintf("%s\tHEAD", headCommit), nil
		}

		resolved, err := resolveRef("https://example.org/repo.git", sha256)
		if err != nil {
			t.Fatalf("Expected no error, got: %v", err)
		}
		if resolved != sha256 {
			t.Errorf("Expected resolved ref %q, got %q", sha256, resolved)
		}
	})

	t.Run("fails if repository is unreachable when commit hash is passed", func(t *testing.T) {
		origGitLsRemote := gitLsRemote
		defer func() { gitLsRemote = origGitLsRemote }()
		gitLsRemote = func(sourceURL string, ref string) (string, error) {
			return "", fmt.Errorf("repository not found")
		}

		_, err := resolveRef("https://example.org/private-repo.git", sha1)
		if err == nil {
			t.Fatalf("Expected error for unreachable repo, got nil")
		}
	})

	t.Run("does not treat short hash as full commit hash", func(t *testing.T) {
		origGitLsRemote := gitLsRemote
		defer func() { gitLsRemote = origGitLsRemote }()
		var calledRef string
		gitLsRemote = func(sourceURL string, ref string) (string, error) {
			calledRef = ref
			return "", fmt.Errorf("unable to resolve ref %s from %s", ref, sourceURL)
		}

		_, err := resolveRef("https://example.org/repo.git", "1234567")
		if err == nil {
			t.Fatalf("Expected error for unresolvable short hash, got nil")
		}
		if calledRef != "1234567" {
			t.Errorf("Expected gitLsRemote to be called with %q, got %q", "1234567", calledRef)
		}
	})
}

func TestStartAcceptsCommitHashRef(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testHarborClientSet, _ := harbor.NewClientSet(&harbor.ClientSetConfig{
		URL: testServer.URL,
	})

	commitHash := "deadbeef1234567890abcdef1234567890abcdef"
	mockTekton := tektonFake.Clientset{}
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: "new-pipelinerun"},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			createdRun := action.(k8sTesting.CreateAction).GetObject().(*tektonPipelineV1.PipelineRun)
			if got := getpipelineRunStringParam(*createdRun, "SOURCE_REFERENCE"); got != commitHash {
				t.Errorf("Expected SOURCE_REFERENCE param to be %q, got %q", commitHash, got)
			}
			if got := getpipelineRunStringParam(*createdRun, "UNRESOLVED_SOURCE_REFERENCE"); got != commitHash {
				t.Errorf("Expected UNRESOLVED_SOURCE_REFERENCE param to be %q, got %q", commitHash, got)
			}
			return true, &fakePipelineRun, nil
		},
	)

	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:  testServer.URL,
			Builder:           "dummy-builder",
			Runner:            "dummy-runner",
			OkToKeep:          1,
			FailedToKeep:      2,
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	origGitLsRemote := gitLsRemote
	defer func() { gitLsRemote = origGitLsRemote }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		if ref != "HEAD" {
			t.Errorf("Expected gitLsRemote to be called with HEAD, got %q", ref)
		}
		return "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\tHEAD", nil
	}

	code, response := Start(
		&api,
		"https://example.org/dummy-source-url",
		commitHash,
		"dummy-image-name",
		"dummy-tool",
		nil,
		false,
		false,
	)

	if code != 200 {
		t.Fatalf("Expected 200 response, got: %d (%v)", code, response)
	}

	gottenNewBuild := response.(gen.StartResponse).NewBuild
	if *gottenNewBuild.ResolvedRef != commitHash {
		t.Fatalf("Expected resolved ref %q, got %q", commitHash, *gottenNewBuild.ResolvedRef)
	}
	if *gottenNewBuild.Parameters.Ref != commitHash {
		t.Fatalf("Expected parameters ref %q, got %q", commitHash, *gottenNewBuild.Parameters.Ref)
	}
}

func TestStartReturnsNewBuildName(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testConfig)

	mockTekton := tektonFake.Clientset{}
	expectedName := "new-pipelinerun"
	expectedRef := "dummy-ref"
	expectedImageName := "dummy-image-name"
	expectedSourceURL := "https://example.org/dummy-source-url"
	expectedEnvvars := map[string]string{
		"GOOD_NAME1": "silly value 1",
		"GOOD_NAME2": "silly value 2",
	}
	expectedResolvedRef := "1234567890abcdef1234567890abcdef12345678"
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: expectedName},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			createdRun := action.(k8sTesting.CreateAction).GetObject().(*tektonPipelineV1.PipelineRun)
			if gottenSourceURL := getpipelineRunStringParam(*createdRun, "SOURCE_URL"); gottenSourceURL != expectedSourceURL {
				t.Errorf("Expected SOURCE_URL param to be %q, got %q", expectedSourceURL, gottenSourceURL)
			}
			if gottenSourceReference := getpipelineRunStringParam(*createdRun, "SOURCE_REFERENCE"); gottenSourceReference != expectedResolvedRef {
				t.Errorf("Expected SOURCE_REFERENCE param to be %q, got %q", expectedResolvedRef, gottenSourceReference)
			}
			expectedAppImage := fmt.Sprintf("%s/tool-dummy-tool/%s:latest", strings.TrimPrefix(testServer.URL, "http://"), expectedImageName)
			if gottenAppImage := getpipelineRunStringParam(*createdRun, "APP_IMAGE"); gottenAppImage != expectedAppImage {
				t.Errorf("Expected APP_IMAGE param to be %q, got %q", expectedAppImage, gottenAppImage)
			}
			gottenEnvvars := getpipelineRunArrayParam(*createdRun, "ENV_VARS")
			for envvarName, envvarValue := range expectedEnvvars {
				if !slices.Contains(gottenEnvvars, fmt.Sprintf("%s=%s", envvarName, envvarValue)) {
					t.Errorf("Expected ENV_VARS param to contain %s=%s, got %v", envvarName, envvarValue, gottenEnvvars)
				}
			}
			if gottenBuilderImage := getpipelineRunStringParam(*createdRun, "BUILDER_IMAGE"); gottenBuilderImage != "dummy-builder" {
				t.Errorf("Expected BUILDER_IMAGE param to be %q, got %q", "dummy-builder", gottenBuilderImage)
			}
			if gottenRunImage := getpipelineRunStringParam(*createdRun, "RUN_IMAGE"); gottenRunImage != "dummy-runner" {
				t.Errorf("Expected RUN_IMAGE param to be %q, got %q", "dummy-runner", gottenRunImage)
			}
			return true, &fakePipelineRun, nil
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:  testServer.URL,
			Builder:           "dummy-builder",
			Runner:            "dummy-runner",
			OkToKeep:          1,
			FailedToKeep:      2,
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	origRunCommand := gitLsRemote
	defer func() { gitLsRemote = origRunCommand }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return fmt.Sprintf("%s\tHEAD", expectedResolvedRef), nil
	}

	code, response := Start(
		&api,
		expectedSourceURL,
		expectedRef,
		expectedImageName,
		"dummy-tool",
		expectedEnvvars,
		false,
		false,
	)

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}

	gottenNewBuild := response.(gen.StartResponse).NewBuild
	if *gottenNewBuild.Name != expectedName {
		t.Fatalf("Got an unexpected name for the new build, got '%s', expected '%s'", *gottenNewBuild.Name, expectedName)
	}

	if *gottenNewBuild.Parameters.Ref != expectedRef {
		t.Fatalf("Got an unexpected ref for the new build, got '%s', expected '%s'", *gottenNewBuild.Parameters.Ref, expectedRef)
	}

	if gottenNewBuild.Parameters.SourceUrl != expectedSourceURL {
		t.Fatalf("Got an unexpected source url for the new build, got '%s', expected '%s'", gottenNewBuild.Parameters.SourceUrl, expectedSourceURL)
	}

	for varName, value := range expectedEnvvars {
		if gottenNewBuild.Parameters.Envvars == nil {
			t.Fatalf("Got an unexpected envvars for the new build, got nil, expected '%v'", expectedEnvvars)
		} else if (*gottenNewBuild.Parameters.Envvars)[varName] != value {
			t.Fatalf("Got an unexpected envvars for the new build, got '%v', expected '%v'", *gottenNewBuild.Parameters.Envvars, expectedEnvvars)
		}
	}

	if *gottenNewBuild.ResolvedRef != expectedResolvedRef {
		t.Fatalf("Got an unexpected resolved ref for the new build, got '%s', expected '%s'", *gottenNewBuild.ResolvedRef, expectedResolvedRef)
	}

	if *gottenNewBuild.Parameters.UseLatestVersions != false {
		t.Fatalf("Got an unexpected use-latest-versions for the new build, got '%v', expected '%v'", *gottenNewBuild.Parameters.UseLatestVersions, false)
	}

	if *gottenNewBuild.Parameters.UseDeprecatedVersions != false {
		t.Fatalf("Got an unexpected use-deprecated-versions for the new build, got '%v', expected '%v'", *gottenNewBuild.Parameters.UseDeprecatedVersions, false)
	}
}

func TestStartUsesDefaultRefAndImageNameIfNotPassed(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testHarborConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testHarborConfig)

	mockTekton := tektonFake.Clientset{}
	fakePipelineRunName := "new-pipelinerun"
	expectedResolvedRef := "1234567890abcdef1234567890abcdef12345678"
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: fakePipelineRunName},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			createdRun := action.(k8sTesting.CreateAction).GetObject().(*tektonPipelineV1.PipelineRun)
			if gottenSourceReference := getpipelineRunStringParam(*createdRun, "SOURCE_REFERENCE"); gottenSourceReference != expectedResolvedRef {
				t.Errorf("Expected SOURCE_REFERENCE param to be %q, got %q", expectedResolvedRef, gottenSourceReference)
			}
			expectedAppImage := fmt.Sprintf("%s/tool-dummy-tool/tool-dummy-tool:latest", strings.TrimPrefix(testServer.URL, "http://"))
			if gottenAppImage := getpipelineRunStringParam(*createdRun, "APP_IMAGE"); gottenAppImage != expectedAppImage {
				t.Errorf("Expected APP_IMAGE param to be %q, got %q", expectedAppImage, gottenAppImage)
			}
			return true, &fakePipelineRun, nil
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:  testServer.URL,
			Builder:           "dummy-builder",
			Runner:            "dummy-runner",
			OkToKeep:          1,
			FailedToKeep:      2,
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	origGitLsRemote := gitLsRemote
	defer func() { gitLsRemote = origGitLsRemote }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		if ref != "HEAD" {
			t.Errorf("Expected to resolve ref %q, got %q", "HEAD", ref)
		}
		return fmt.Sprintf("%s\tHEAD", expectedResolvedRef), nil
	}

	code, _ := Start(
		&api,
		"https://example.org/dummy-source-url",
		"",
		"",
		"dummy-tool",
		nil,
		false,
		false,
	)

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}
}

func TestStartUsesLatestBuilderAndRunnerVersionsIfPassed(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testConfig)

	mockTekton := tektonFake.Clientset{}
	name := "new-pipelinerun"
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: name},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			createdRun := action.(k8sTesting.CreateAction).GetObject().(*tektonPipelineV1.PipelineRun)
			if gottenBuilderImage := getpipelineRunStringParam(*createdRun, "BUILDER_IMAGE"); gottenBuilderImage != "latest-dummy-builder" {
				t.Errorf("Expected BUILDER_IMAGE param to be %q, got %q", "latest-dummy-builder", gottenBuilderImage)
			}
			if gottenRunImage := getpipelineRunStringParam(*createdRun, "RUN_IMAGE"); gottenRunImage != "latest-dummy-runner" {
				t.Errorf("Expected RUN_IMAGE param to be %q, got %q", "latest-dummy-runner", gottenRunImage)
			}
			return true, &fakePipelineRun, nil
		},
	)
	origRunCommand := gitLsRemote
	defer func() { gitLsRemote = origRunCommand }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return fmt.Sprintf("%s\tHEAD", "resolvedref"), nil
	}
	oneHour, _ := time.ParseDuration("1h")
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:     testServer.URL,
			Builder:              "dummy-builder",
			Runner:               "dummy-runner",
			LatestBuilder:        "latest-dummy-builder",
			LatestRunner:         "latest-dummy-runner",
			DeprecatedBuilder:    "deprecated-dummy-builder",
			DeprecatedRunner:     "deprecated-dummy-runner",
			DeprecatedValidUntil: time.Now().Add(oneHour),
			OkToKeep:             1,
			FailedToKeep:         2,
			BuildIdPrefix:        BuildIdPrefix,
			BuildNamespace:       BuildNamespace,
			MaxParallelBuilds:    1,
		},
	}

	code, response := Start(
		&api,
		"https://example.org/dummy-source-url",
		"dummy-ref",
		"dummy-image-name",
		"dummy-tool",
		nil,
		true,
		false,
	)

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}

	gottenNewBuild := response.(gen.StartResponse).NewBuild
	if *gottenNewBuild.Parameters.UseLatestVersions != true {
		t.Fatalf("Got an unexpected use-latest-versions for the new build, got '%v', expected '%v'", *gottenNewBuild.Parameters.UseLatestVersions, true)
	}

}

func TestStartUsesDeprecatedBuilderAndRunnerVersionsIfPassed(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testConfig)

	mockTekton := tektonFake.Clientset{}
	name := "new-pipelinerun"
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: name},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			createdRun := action.(k8sTesting.CreateAction).GetObject().(*tektonPipelineV1.PipelineRun)
			if gottenBuilderImage := getpipelineRunStringParam(*createdRun, "BUILDER_IMAGE"); gottenBuilderImage != "deprecated-dummy-builder" {
				t.Errorf("Expected BUILDER_IMAGE param to be %q, got %q", "deprecated-dummy-builder", gottenBuilderImage)
			}
			if gottenRunImage := getpipelineRunStringParam(*createdRun, "RUN_IMAGE"); gottenRunImage != "deprecated-dummy-runner" {
				t.Errorf("Expected RUN_IMAGE param to be %q, got %q", "deprecated-dummy-runner", gottenRunImage)
			}
			return true, &fakePipelineRun, nil
		},
	)
	origRunCommand := gitLsRemote
	defer func() { gitLsRemote = origRunCommand }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return fmt.Sprintf("%s\tHEAD", "resolvedref"), nil
	}
	oneHour, _ := time.ParseDuration("1h")
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:     testServer.URL,
			Builder:              "dummy-builder",
			Runner:               "dummy-runner",
			LatestBuilder:        "latest-dummy-builder",
			LatestRunner:         "latest-dummy-runner",
			DeprecatedBuilder:    "deprecated-dummy-builder",
			DeprecatedRunner:     "deprecated-dummy-runner",
			DeprecatedValidUntil: time.Now().Add(oneHour),
			OkToKeep:             1,
			FailedToKeep:         2,
			BuildIdPrefix:        BuildIdPrefix,
			BuildNamespace:       BuildNamespace,
			MaxParallelBuilds:    1,
		},
	}

	code, response := Start(
		&api,
		"https://example.org/dummy-source-url",
		"dummy-ref",
		"dummy-image-name",
		"dummy-tool",
		nil,
		false,
		true,
	)

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}

	gottenNewBuild := response.(gen.StartResponse).NewBuild
	if *gottenNewBuild.Parameters.UseDeprecatedVersions != true {
		t.Fatalf("Got an unexpected use-deprecated-versions for the new build, got '%v', expected '%v'", *gottenNewBuild.Parameters.UseDeprecatedVersions, true)
	}

	gottenResponseMessages := response.(gen.StartResponse).Messages
	if len(*gottenResponseMessages.Warning) == 0 {
		t.Fatalf("I was expecting a warning message, got none")
	}

}

func TestStartUsesLatestBuilderAndRunnerVersionsIfLatestAndDeprecatedPassed(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testHarborConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testHarborConfig)

	mockTekton := tektonFake.Clientset{}
	fakePipelineRunName := "new-pipelinerun"
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: fakePipelineRunName},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			createdRun := action.(k8sTesting.CreateAction).GetObject().(*tektonPipelineV1.PipelineRun)
			if gottenBuilderImage := getpipelineRunStringParam(*createdRun, "BUILDER_IMAGE"); gottenBuilderImage != "latest-dummy-builder" {
				t.Errorf("Expected BUILDER_IMAGE param to be %q, got %q", "latest-dummy-builder", gottenBuilderImage)
			}
			if gottenRunImage := getpipelineRunStringParam(*createdRun, "RUN_IMAGE"); gottenRunImage != "latest-dummy-runner" {
				t.Errorf("Expected RUN_IMAGE param to be %q, got %q", "latest-dummy-runner", gottenRunImage)
			}
			return true, &fakePipelineRun, nil
		},
	)
	origGitLsRemote := gitLsRemote
	defer func() { gitLsRemote = origGitLsRemote }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return fmt.Sprintf("%s\tHEAD", "resolvedref"), nil
	}
	oneHour, _ := time.ParseDuration("1h")
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:     testServer.URL,
			Builder:              "dummy-builder",
			Runner:               "dummy-runner",
			LatestBuilder:        "latest-dummy-builder",
			LatestRunner:         "latest-dummy-runner",
			DeprecatedBuilder:    "deprecated-dummy-builder",
			DeprecatedRunner:     "deprecated-dummy-runner",
			DeprecatedValidUntil: time.Now().Add(oneHour),
			OkToKeep:             1,
			FailedToKeep:         2,
			BuildIdPrefix:        BuildIdPrefix,
			BuildNamespace:       BuildNamespace,
			MaxParallelBuilds:    1,
		},
	}

	code, _ := Start(
		&api,
		"https://example.org/dummy-source-url",
		"dummy-ref",
		"dummy-image-name",
		"dummy-tool",
		nil,
		true,
		true,
	)

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}
}

func TestStartUsesDeprecatedBuilderThrowsErrorIfDeprecatedBuilderValidUntilExpired(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	testConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testConfig)

	mockTekton := tektonFake.Clientset{}
	name := "new-pipelinerun"
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: name},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, &fakePipelineRun, nil
		},
	)
	origRunCommand := gitLsRemote
	defer func() { gitLsRemote = origRunCommand }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return fmt.Sprintf("%s\tHEAD", "resolvedref"), nil
	}
	oneHour, _ := time.ParseDuration("1h")
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:     testServer.URL,
			Builder:              "dummy-builder",
			Runner:               "dummy-runner",
			LatestBuilder:        "latest-dummy-builder",
			LatestRunner:         "latest-dummy-runner",
			DeprecatedBuilder:    "deprecated-dummy-builder",
			DeprecatedRunner:     "deprecated-dummy-runner",
			DeprecatedValidUntil: time.Now().Add(-oneHour),
			OkToKeep:             1,
			FailedToKeep:         2,
			BuildIdPrefix:        BuildIdPrefix,
			BuildNamespace:       BuildNamespace,
			MaxParallelBuilds:    1,
		},
	}

	code, response := Start(
		&api,
		"https://example.org/dummy-source-url",
		"dummy-ref",
		"dummy-image-name",
		"dummy-tool",
		nil,
		false,
		true,
	)

	if code != 400 {
		t.Fatalf("I was expecting a 400 response, got: %d", code)
	}

	gottenResponse := response.(gen.ResponseMessages)
	if !strings.Contains((*gottenResponse.Error)[0], "Deprecated version are not supported anymore") {
		t.Fatalf("Got an unexpected error from deprecated version, for the new build, got '%v', expected '%v'", *gottenResponse.Error, "Deprecated version are not supported anymore.*")
	}

}

func TestStartReturnsWarningMessageIfQuotaIsAbove90(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodPost:
			// for CreateHarborProjectForTool
			rw.WriteHeader(http.StatusCreated)
		case http.MethodGet, http.MethodHead:
			// for GetHarborQuota
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write([]byte(`{"quota": {"hard": {"storage": 100}, "used": {"storage": 95}}}`))
		default:
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(rw, "Should not have been called, got method %s, URI %s", req.Method, req.RequestURI)
		}
	})
	testServer := httptest.NewServer(mux)
	defer testServer.Close()
	testConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testConfig)

	mockTekton := tektonFake.Clientset{}
	expectedName := "new-pipelinerun"
	expectedRef := "dummy-ref"
	expectedImageName := "dummy-image-name"
	expectedSourceURL := "https://example.org/dummy-source-url"
	expectedEnvvars := map[string]string{}
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: expectedName},
	}
	mockTekton.PrependReactor(
		"create",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, &fakePipelineRun, nil
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
			Harbor: testHarborClientSet,
		},
		Config: Config{
			HarborRepository:  testServer.URL,
			Builder:           "dummy-builder",
			Runner:            "dummy-runner",
			OkToKeep:          1,
			FailedToKeep:      2,
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	origRunCommand := gitLsRemote
	defer func() { gitLsRemote = origRunCommand }()
	gitLsRemote = func(sourceURL string, ref string) (string, error) {
		return "1234567890abcdef1234567890abcdef12345678\tHEAD", nil
	}

	code, response := Start(
		&api,
		expectedSourceURL,
		expectedRef,
		expectedImageName,
		"dummy-tool",
		expectedEnvvars,
		false,
		false,
	)

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}

	gottenResponseMessage := response.(gen.StartResponse).Messages
	if len(*gottenResponseMessage.Warning) == 0 {
		t.Fatalf("I was expecting a warning message, got none")
	}
}

func TestDeleteReturnsErrorIfNotAllowed(t *testing.T) {
	api := BuildsApi{
		Clients: Clients{},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, _ := Delete(
		&api,
		"dummy-build-id",
		"dummy-tool-name",
	)

	if code != 401 {
		t.Fatalf("I was expecting a 401 response, got: %d", code)
	}

}

func TestDeleteReturnsNotFoundIfNoBuildsThere(t *testing.T) {
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: make([]tektonPipelineV1.PipelineRun, 0),
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, _ := Delete(
		&api,
		fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix),
		"dummy-tool",
	)

	if code != 404 {
		t.Fatalf("I was expecting a 404 response, got: %d", code)
	}

}

func TestDeleteReturnsInternalServerErrorOnException(t *testing.T) {
	mockTekton := tektonFake.Clientset{}
	mockTekton.PrependReactor(
		"delete",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, nil, fmt.Errorf("Dummy error")
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, _ := Delete(
		&api,
		fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix),
		"dummy-tool",
	)

	if code != 500 {
		t.Fatalf("I was expecting a 500 response, got: %d", code)
	}
}

func TestDeleteReturnsDeletedBuildName(t *testing.T) {
	mockTekton := tektonFake.Clientset{}
	expectedId := fmt.Sprintf("dummy-tool%sbuild", BuildIdPrefix)
	mockTekton.PrependReactor(
		"delete",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, nil, nil
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, response := Delete(
		&api,
		expectedId,
		"dummy-tool",
	)

	recorder := httptest.NewRecorder()

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got (%s): %v", recorder.Result().Status, recorder.Body.String())
	}

	deletedResponse := response.(gen.DeleteResponse)
	if *deletedResponse.Id != expectedId {
		t.Fatalf("Got unexpected build id, expected '%s', got '%s'", expectedId, *deletedResponse.Id)
	}
}

func TestListReturnsInternalServerErrorOnException(t *testing.T) {
	mockTekton := tektonFake.Clientset{}
	mockTekton.PrependReactor(
		"list",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, nil, fmt.Errorf("Dummy error")
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	var ctx echo.Context

	code, _ := List(
		ctx,
		&api,
		"dummy-tool",
	)

	if code != 500 {
		t.Fatalf("I was expecting a 500 response, got: %d", code)
	}
}

func TestListReturnsBuilds(t *testing.T) {
	toolName := "dummy-tool"
	expectedBuildId := fmt.Sprintf("%s%sbuild", toolName, BuildIdPrefix)
	taskRun, childReferences := getFakeTaskRun(expectedBuildId, toolName, "sha256:dummy")
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				{
					ObjectMeta: v1.ObjectMeta{Name: expectedBuildId, Namespace: BuildNamespace, Labels: map[string]string{"user": toolName}},
					Spec: tektonPipelineV1.PipelineRunSpec{
						Params: []tektonPipelineV1.Param{
							{Name: "BUILDER_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-builder:22-cnb"}},
							{Name: "RUN_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-runner:22-cnb"}},
							{Name: "APP_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "192.168.188.129/tool-minikube-user/tool-raymond:latest"}},
							{Name: "SOURCE_URL", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "https://github.com/david-caro/wm-lol"}},
							{Name: "SOURCE_REFERENCE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "resolvedreferencevalue"}},
							{Name: "UNRESOLVED_SOURCE_REFERENCE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "unresolvedreferencevalue"}},
						},
					},
					Status: tektonPipelineV1.PipelineRunStatus{
						Status: knative.Status{Conditions: knative.Conditions{{Type: "Succeeded", Status: "True", Message: "All Tasks Succeeded", Reason: "Succeeded"}}},
						PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
							CompletionTime:  &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
							StartTime:       &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
							Results:         []tektonPipelineV1.PipelineRunResult{},
							ChildReferences: childReferences,
						},
					},
				},
			},
		},
		taskRun,
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	ctx, _ := getContextWithRequest("GET", "/builds", nil)
	code, response := List(
		*ctx,
		&api,
		toolName,
	)

	recorder := httptest.NewRecorder()

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got (%s): %v", recorder.Result().Status, recorder.Body.String())
	}

	listResponse := response.(gen.ListResponse)
	if len(*listResponse.Builds) != 1 {
		t.Fatalf("Got unexpected number of builds, expected 1, got %d", len(*listResponse.Builds))
	}
	if *(*listResponse.Builds)[0].BuildId != expectedBuildId {
		t.Fatalf("Got unexpected build id, expected '%s', got '%s'", expectedBuildId, *(*listResponse.Builds)[0].BuildId)
	}
	expectedDestinationImage := "192.168.188.129/tool-minikube-user/tool-raymond:latest@sha256:dummy"
	if *(*listResponse.Builds)[0].DestinationImage != expectedDestinationImage {
		t.Fatalf("Got unexpected destination image, expected '%s', got '%s'", expectedDestinationImage, *(*listResponse.Builds)[0].DestinationImage)
	}
}

func TestGetPipelineRunParam(t *testing.T) {
	type param struct {
		name  string
		value string
	}

	data := [5]param{
		{
			name:  "BUILDER_IMAGE",
			value: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-builder:22-cnb",
		},
		{
			name:  "RUN_IMAGE",
			value: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-runner:22-cnb",
		},
		{
			name:  "APP_IMAGE",
			value: "192.168.188.129/tool-minikube-user/tool-raymond:latest",
		},
		{
			name:  "SOURCE_URL",
			value: "https://github.com/david-caro/wm-lol",
		},
		{
			name:  "SOURCE_REFERENCE",
			value: "value4",
		},
	}

	pipelinerun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: "test", Namespace: "test", Labels: map[string]string{"user": "test"}},
		Spec: tektonPipelineV1.PipelineRunSpec{
			Params: []tektonPipelineV1.Param{
				{Name: data[0].name, Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: data[0].value}},
				{Name: data[1].name, Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: data[1].value}},
				{Name: data[2].name, Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: data[2].value}},
				{Name: data[3].name, Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: data[3].value}},
				{Name: data[4].name, Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: data[4].value}},
			},
		},
		Status: tektonPipelineV1.PipelineRunStatus{
			Status: knative.Status{Conditions: knative.Conditions{{Type: "Succeeded", Status: "True", Message: "All Tasks Succeeded", Reason: "Succeeded"}}},
			PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
				CompletionTime: &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
				StartTime:      &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
			},
		},
	}

	// valid params
	for _, element := range data {
		result := getpipelineRunStringParam(pipelinerun, element.name)
		if result != element.value {
			t.Fatalf("Unexpected getpipelineRunParam() result for param '%s'. Expected '%s', but got '%s'.", element.name, element.value, result)
		}
	}

	// invalid param
	expected := "unknown"
	result := getpipelineRunStringParam(pipelinerun, "non-existant")
	if result != expected {
		t.Fatalf("Unexpected getpipelineRunParam() result for non-existant param. Expected '%s', but got '%s'.", expected, result)
	}
}

func TestGetReturnsBuildsOk(t *testing.T) {
	toolName := "dummy-tool"
	buildId := fmt.Sprintf("%s%sbuild", toolName, BuildIdPrefix)
	taskRun, childReferences := getFakeTaskRun(buildId, toolName, "sha256:dummy")
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				{
					ObjectMeta: v1.ObjectMeta{Name: buildId, Namespace: BuildNamespace, Labels: map[string]string{"user": toolName}},
					Spec: tektonPipelineV1.PipelineRunSpec{
						Params: []tektonPipelineV1.Param{
							{Name: "BUILDER_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-builder:22-cnb"}},
							{Name: "RUN_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-runner:22-cnb"}},
							{Name: "APP_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "192.168.188.129/tool-minikube-user/tool-raymond:latest"}},
							{Name: "SOURCE_URL", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "https://github.com/david-caro/wm-lol"}},
							{Name: "SOURCE_REFERENCE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "value4"}},
						},
					},
					Status: tektonPipelineV1.PipelineRunStatus{
						Status: knative.Status{Conditions: knative.Conditions{{Type: "Succeeded", Status: "True", Message: "All Tasks Succeeded", Reason: "Succeeded"}}},
						PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
							CompletionTime:  &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
							StartTime:       &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
							ChildReferences: childReferences,
						},
					},
				},
			},
		},
		taskRun,
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	recorder := httptest.NewRecorder()
	ctx, _ := getContextWithRequest("GET", "/builds/mybuild", nil)
	code, response := Get(
		*ctx,
		&api,
		buildId,
		toolName,
	)

	expected_code := http.StatusOK
	if code != expected_code {
		t.Fatalf("I was expecting a '%d' response, got (%d): %v", expected_code, code, recorder.Body.String())
	}

	getResponse := response.(gen.GetResponse)
	if *getResponse.Build.BuildId != buildId {
		t.Fatalf("Got unexpected build id, expected '%s', got '%s'", buildId, *getResponse.Build.BuildId)
	}
	expectedDestinationImage := "192.168.188.129/tool-minikube-user/tool-raymond:latest@sha256:dummy"
	if *getResponse.Build.DestinationImage != expectedDestinationImage {
		t.Fatalf("Got unexpected destination image, expected '%s', got '%s'", expectedDestinationImage, *getResponse.Build.DestinationImage)
	}
}

func TestGetReturnsBuildsNotAuth(t *testing.T) {
	toolName := "dummy-tool"
	buildId := "some-non-authorized-build-name"
	mockTekton := tektonFake.NewSimpleClientset()
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	recorder := httptest.NewRecorder()
	var ctx echo.Context
	code, response := Get(
		ctx,
		&api,
		buildId,
		toolName,
	)

	expected_code := http.StatusUnauthorized
	if code != expected_code {
		t.Fatalf("I was expecting a '%d' response, got '%d'. %v", expected_code, code, recorder.Body.String())
	}

	expected_response := fmt.Sprintf("Build '%s' does not exist or belong to tool '%s'. Double check the name and try again.", buildId, toolName)
	resp := response.(gen.ResponseMessages)
	if (*resp.Error)[0] != expected_response {
		t.Fatalf("Expected response '%s' but got '%s'", expected_response, (*resp.Error)[0])
	}
}

func TestGetReturnsBuildsNotFound(t *testing.T) {
	toolName := "dummy-tool"
	buildId := fmt.Sprintf("%s%sbuild", toolName, BuildIdPrefix)
	mockTekton := tektonFake.NewSimpleClientset()
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	recorder := httptest.NewRecorder()
	var ctx echo.Context
	code, response := Get(
		ctx,
		&api,
		buildId,
		toolName,
	)

	expected_code := http.StatusNotFound
	if code != expected_code {
		t.Fatalf("I was expecting a '%d' response, got '%d'. %v", expected_code, code, recorder.Body.String())
	}

	expected_response := fmt.Sprintf("Build with id %s not found.", buildId)
	resp := response.(gen.ResponseMessages)
	if (*resp.Error)[0] != expected_response {
		t.Fatalf("Expected response '%s' but got '%s'", expected_response, (*resp.Error)[0])
	}
}

func TestGetReturnsAPIError(t *testing.T) {
	toolName := "dummy-tool"
	buildId := fmt.Sprintf("%s%sbuild", toolName, BuildIdPrefix)

	mockTekton := tektonFake.Clientset{}
	mockTekton.PrependReactor("list", "pipelineruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, fmt.Errorf("Dummy error!")
	})
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	recorder := httptest.NewRecorder()
	var ctx echo.Context
	code, response := Get(
		ctx,
		&api,
		buildId,
		toolName,
	)

	expected_code := http.StatusInternalServerError
	if code != expected_code {
		t.Fatalf("I was expecting a '%d' response, got '%d'. %v", expected_code, code, recorder.Body.String())
	}

	expected_response := "Unable to get build! This might be a bug. Please contact a Toolforge admin."
	resp := response.(gen.ResponseMessages)
	if (*resp.Error)[0] != expected_response {
		t.Fatalf("Expected response '%s' but got '%s'", expected_response, (*resp.Error)[0])
	}
}

func TestCancelReturnsErrorIfNotAllowed(t *testing.T) {
	api := BuildsApi{
		Clients: Clients{},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	code, _ := Cancel(
		&api,
		"dummy-build-id",
		"dummy-tool-name",
	)

	if code != 401 {
		t.Fatalf("I was expecting a 401 response, got: %d", code)
	}
}

func TestCancelReturnsNotFoundIfNoBuildsThere(t *testing.T) {
	toolName := "dummy-tool"
	buildId := fmt.Sprintf("%s%sbuild", toolName, BuildIdPrefix)
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: make([]tektonPipelineV1.PipelineRun, 0),
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	code, _ := Cancel(
		&api,
		buildId,
		toolName,
	)

	if code != 404 {
		t.Fatalf("I was expecting a 404 response, got: %d", code)
	}
}

func TestCancelReturnsInternalServerErrorOnException(t *testing.T) {
	toolName := "dummy-tool"
	buildId := fmt.Sprintf("%s%sbuild", toolName, BuildIdPrefix)
	mockTekton := tektonFake.Clientset{}
	fakePipelineRun := tektonPipelineV1.PipelineRun{
		ObjectMeta: v1.ObjectMeta{Name: buildId, Namespace: BuildNamespace, Labels: map[string]string{"user": toolName}},
	}

	mockTekton.PrependReactor(
		"get",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, nil, fmt.Errorf("dummy error")
		},
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}
	code, _ := Cancel(&api, buildId, toolName)
	if code != 500 {
		t.Fatalf("I was expecting a 500 response, got: %d", code)
	}

	mockTekton.PrependReactor(
		"get",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, &fakePipelineRun, nil
		},
	)
	mockTekton.PrependReactor(
		"update",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			return true, nil, fmt.Errorf("dummy error")
		},
	)
	api.Clients.Tekton = &mockTekton
	code, _ = Cancel(&api, buildId, toolName)
	if code != 500 {
		t.Fatalf("I was expecting a 500 response, got: %d", code)
	}
}

func TestCancelReturnsConflictIfBuildIsNotCancellable(t *testing.T) {
	toolName := "dummy-tool"
	mockTekton := tektonFake.Clientset{}
	uncancellablePipelineRuns := []tektonPipelineV1.PipelineRun{
		{
			ObjectMeta: v1.ObjectMeta{
				Name:      fmt.Sprintf("%s%s-successful-build", toolName, BuildIdPrefix),
				Namespace: BuildNamespace, Labels: map[string]string{"user": toolName},
			},
			Status: tektonPipelineV1.PipelineRunStatus{
				Status: knative.Status{Conditions: knative.Conditions{{Status: "True"}}},
				PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
					CompletionTime: &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
					StartTime:      &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
				},
			},
		},
		{
			ObjectMeta: v1.ObjectMeta{
				Name:      fmt.Sprintf("%s%s-failed-build", toolName, BuildIdPrefix),
				Namespace: BuildNamespace, Labels: map[string]string{"user": toolName},
			},
			Status: tektonPipelineV1.PipelineRunStatus{
				Status: knative.Status{Conditions: knative.Conditions{{Status: "False"}}},
				PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
					CompletionTime: &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
					StartTime:      &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
				},
			},
		},
		{
			ObjectMeta: v1.ObjectMeta{
				Name:      fmt.Sprintf("%s%s-timedout-build", toolName, BuildIdPrefix),
				Namespace: BuildNamespace, Labels: map[string]string{"user": toolName},
			},
			Status: tektonPipelineV1.PipelineRunStatus{
				Status: knative.Status{Conditions: knative.Conditions{{Status: "False", Reason: "PipelineRunTimeout"}}},
				PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
					CompletionTime: &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
					StartTime:      &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
				},
			},
		},
		{
			ObjectMeta: v1.ObjectMeta{
				Name:      fmt.Sprintf("%s%s-cancelled-build", toolName, BuildIdPrefix),
				Namespace: BuildNamespace, Labels: map[string]string{"user": toolName},
			},
			Status: tektonPipelineV1.PipelineRunStatus{
				Status: knative.Status{Conditions: knative.Conditions{{Status: "False", Reason: "PipelineRunCancelled"}}},
				PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
					CompletionTime: &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
					StartTime:      &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
				},
			},
		},
	}

	for _, pipelineRun := range uncancellablePipelineRuns {
		mockTekton.PrependReactor(
			"get",
			"pipelineruns",
			func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
				return true, &pipelineRun, nil
			},
		)
		api := BuildsApi{
			Clients: Clients{
				Tekton: &mockTekton,
			},
			Config: Config{
				OkToKeep:          1,
				FailedToKeep:      2,
				BuildIdPrefix:     BuildIdPrefix,
				BuildNamespace:    BuildNamespace,
				MaxParallelBuilds: 1,
			},
		}
		code, _ := Cancel(&api, pipelineRun.Name, toolName)
		if code != 409 {
			t.Fatalf("I was expecting a 409 response, got: %d", code)
		}
	}
}

func TestCancelReturnsCancelledBuild(t *testing.T) {
	toolName := "dummy-tool"
	buildId := fmt.Sprintf("%s%sbuild", toolName, BuildIdPrefix)
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				{
					ObjectMeta: v1.ObjectMeta{Name: buildId, Namespace: BuildNamespace, Labels: map[string]string{"user": toolName}},
					Spec: tektonPipelineV1.PipelineRunSpec{
						Params: []tektonPipelineV1.Param{
							{Name: "RUN_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-runner:22-cnb"}},
							{Name: "APP_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "192.168.188.129/tool-minikube-user/tool-raymond:latest"}},
							{Name: "SOURCE_URL", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "https://github.com/david-caro/wm-lol"}},
							{Name: "SOURCE_REFERENCE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "value4"}},
						},
					},
					Status: tektonPipelineV1.PipelineRunStatus{
						Status: knative.Status{Conditions: knative.Conditions{{Reason: "Running", Status: "Unknown"}}},
						PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
							StartTime: &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
						},
					},
				},
			},
		},
	)

	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	mockTekton.PrependReactor(
		"update",
		"pipelineruns",
		func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
			updatedRun := action.(k8sTesting.UpdateAction).GetObject().(*tektonPipelineV1.PipelineRun)
			if updatedRun.Spec.Status != tektonPipelineV1.PipelineRunSpecStatusCancelled {
				t.Errorf("Expected the build status to be %q, got %q", tektonPipelineV1.PipelineRunSpecStatusCancelled, updatedRun.Spec.Status)
			}
			return true, updatedRun, nil
		},
	)
	code, response := Cancel(&api, buildId, toolName)
	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}

	cancelResponse := response.(gen.CancelResponse)
	if *cancelResponse.Id != buildId {
		t.Fatalf("Got unexpected build id, expected '%s', got '%s'", buildId, *cancelResponse.Id)
	}
}

func TestLatestReturnsBuildsOk(t *testing.T) {
	toolName := "dummy-tool"
	baseBuildId := fmt.Sprintf("%s%sbuild", toolName, BuildIdPrefix)
	latestBuildId := fmt.Sprintf("%s-some", baseBuildId)
	taskRun, childReferences := getFakeTaskRun(latestBuildId, toolName, "sha256:dummy")
	mockTekton := tektonFake.NewSimpleClientset(
		&tektonPipelineV1.PipelineRunList{
			Items: []tektonPipelineV1.PipelineRun{
				{
					ObjectMeta: v1.ObjectMeta{Name: fmt.Sprintf("%s-2022", baseBuildId), Namespace: BuildNamespace, Labels: map[string]string{"user": toolName}},
					Spec: tektonPipelineV1.PipelineRunSpec{
						Params: []tektonPipelineV1.Param{
							{Name: "RUN_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-runner:22-cnb"}},
							{Name: "APP_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "192.168.188.129/tool-minikube-user/tool-raymond:latest"}},
							{Name: "SOURCE_URL", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "https://github.com/david-caro/wm-lol"}},
							{Name: "SOURCE_REFERENCE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "value4"}},
						},
					},
					Status: tektonPipelineV1.PipelineRunStatus{
						Status: knative.Status{Conditions: knative.Conditions{{Type: "Succeeded", Status: "True", Message: "All Tasks Succeeded", Reason: "Succeeded"}}},
						PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
							CompletionTime: &v1.Time{Time: time.Date(2022, 6, 8, 16, 0, 0, 0, time.UTC)},
							StartTime:      &v1.Time{Time: time.Date(2022, 6, 8, 15, 0, 0, 0, time.UTC)},
						},
					},
				},
				{
					ObjectMeta: v1.ObjectMeta{Name: latestBuildId, Namespace: BuildNamespace, Labels: map[string]string{"user": toolName}},
					Spec: tektonPipelineV1.PipelineRunSpec{
						Params: []tektonPipelineV1.Param{
							{Name: "RUN_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-runner:22-cnb"}},
							{Name: "APP_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "192.168.188.129/tool-minikube-user/tool-raymond:latest"}},
							{Name: "SOURCE_URL", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "https://github.com/david-caro/wm-lol"}},
							{Name: "SOURCE_REFERENCE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "value4"}},
						},
					},
					Status: tektonPipelineV1.PipelineRunStatus{
						Status: knative.Status{Conditions: knative.Conditions{{Type: "Succeeded", Status: "True", Message: "All Tasks Succeeded", Reason: "Succeeded"}}},
						PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
							CompletionTime:  &v1.Time{Time: time.Date(2023, 6, 8, 16, 0, 0, 0, time.UTC)},
							StartTime:       &v1.Time{Time: time.Date(2023, 6, 8, 15, 0, 0, 0, time.UTC)},
							ChildReferences: childReferences,
						},
					},
				},
				{
					ObjectMeta: v1.ObjectMeta{Name: fmt.Sprintf("%s-2021", baseBuildId), Namespace: BuildNamespace, Labels: map[string]string{"user": toolName}},
					Spec: tektonPipelineV1.PipelineRunSpec{
						Params: []tektonPipelineV1.Param{
							{Name: "RUN_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "toolsbeta-harbor.wmcloud.org/toolforge/heroku-runner:22-cnb"}},
							{Name: "APP_IMAGE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "192.168.188.129/tool-minikube-user/tool-raymond:latest"}},
							{Name: "SOURCE_URL", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "https://github.com/david-caro/wm-lol"}},
							{Name: "SOURCE_REFERENCE", Value: tektonPipelineV1.ParamValue{Type: tektonPipelineV1.ParamTypeString, StringVal: "value4"}},
						},
					},
					Status: tektonPipelineV1.PipelineRunStatus{
						Status: knative.Status{Conditions: knative.Conditions{{Type: "Succeeded", Status: "True", Message: "All Tasks Succeeded", Reason: "Succeeded"}}},
						PipelineRunStatusFields: tektonPipelineV1.PipelineRunStatusFields{
							CompletionTime: &v1.Time{Time: time.Date(2021, 6, 8, 16, 0, 0, 0, time.UTC)},
							StartTime:      &v1.Time{Time: time.Date(2021, 6, 8, 15, 0, 0, 0, time.UTC)},
						},
					},
				},
			},
		},
		taskRun,
	)
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	ctx, _ := getContextWithRequest("GET", "/builds/latest", nil)
	recorder := httptest.NewRecorder()
	code, response := Latest(
		*ctx,
		&api,
		toolName,
	)

	expected_code := http.StatusOK
	if code != expected_code {
		t.Fatalf("I was expecting a '%d' response, got (%d): %v", expected_code, code, recorder.Body.String())
	}

	latestResponse := response.(gen.LatestResponse)
	if *latestResponse.Build.BuildId != latestBuildId {
		t.Fatalf("Got unexpected build id, expected '%s', got '%s'", latestBuildId, *latestResponse.Build.BuildId)
	}
	expectedDestinationImage := "192.168.188.129/tool-minikube-user/tool-raymond:latest@sha256:dummy"
	if *latestResponse.Build.DestinationImage != expectedDestinationImage {
		t.Fatalf("Got unexpected destination image, expected '%s', got '%s'", expectedDestinationImage, *latestResponse.Build.DestinationImage)
	}
}

func TestLatestReturnsAPIError(t *testing.T) {
	toolName := "dummy-tool"

	mockTekton := tektonFake.Clientset{}
	mockTekton.PrependReactor("list", "pipelineruns", func(action k8sTesting.Action) (handled bool, ret k8sRuntime.Object, err error) {
		return true, nil, fmt.Errorf("Dummy error!")
	})
	api := BuildsApi{
		Clients: Clients{
			Tekton: &mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	recorder := httptest.NewRecorder()
	var ctx echo.Context
	code, response := Latest(
		ctx,
		&api,
		toolName,
	)

	expected_code := http.StatusInternalServerError
	if code != expected_code {
		t.Fatalf("I was expecting a '%d' response, got '%d'. %v", expected_code, code, recorder.Body.String())
	}

	expected_response := "Unable to get build! This might be a bug. Please contact a Toolforge admin."
	resp := response.(gen.ResponseMessages)
	if (*resp.Error)[0] != expected_response {
		t.Fatalf("Expected response '%s' but got '%s'", expected_response, (*resp.Error)[0])
	}
}

func TestLatestReturnsBuildsNotFound(t *testing.T) {
	toolName := "dummy-tool"
	mockTekton := tektonFake.NewSimpleClientset()
	api := BuildsApi{
		Clients: Clients{
			Tekton: mockTekton,
		},
		Config: Config{
			BuildIdPrefix:     BuildIdPrefix,
			BuildNamespace:    BuildNamespace,
			MaxParallelBuilds: 1,
		},
	}

	recorder := httptest.NewRecorder()
	var ctx echo.Context
	code, response := Latest(
		ctx,
		&api,
		toolName,
	)

	expected_code := http.StatusNotFound
	if code != expected_code {
		t.Fatalf("I was expecting a '%d' response, got '%d'. %v", expected_code, code, recorder.Body.String())
	}

	expected_response := "No builds exist yet."
	resp := response.(gen.ResponseMessages)
	if (*resp.Error)[0] != expected_response {
		t.Fatalf("Expected response '%s' but got '%s'", expected_response, (*resp.Error)[0])
	}
}

func TestCleanReturnsErrorIfHarborApiReturnsUnexpectedError(t *testing.T) {
	api := BuildsApi{
		Clients: Clients{},
		Config:  Config{},
	}
	testCases := map[string]func() *httptest.Server{
		"Unauthorized": func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprintf(rw, `{"errors":[{ "code": "%d", "message": "dummy error" }]}`, http.StatusUnauthorized)
			})
			return httptest.NewServer(mux)
		},
		"BadGateway": func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				rw.WriteHeader(http.StatusBadGateway)
			})
			return httptest.NewServer(mux)
		},
	}
	for testName, testServer := range testCases {
		t.Run(testName, func(t *testing.T) {
			testServer := testServer()
			defer testServer.Close()
			testConfig := &harbor.ClientSetConfig{
				URL: testServer.URL,
			}
			testHarborClientSet, _ := harbor.NewClientSet(testConfig)
			api.Clients.Harbor = testHarborClientSet
			responseCode, response := Clean(&api, "dummy-tool-name")
			if responseCode <= 400 {
				t.Fatalf("I was expecting an error, got return code %d, and response: %v", responseCode, response)
			}
		})
	}
}

func TestCleanHappyPath(t *testing.T) {
	api := BuildsApi{
		Clients: Clients{},
		Config:  Config{},
	}
	numDeletes := 0

	testCases := map[string]struct {
		testServer      func() *httptest.Server
		expectedDeletes int
	}{
		"No artifacts": {expectedDeletes: 0, testServer: func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet && req.URL.Path == "/api/v2.0/projects/tool-dummy-tool-name-no-artifacts/repositories" {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write([]byte(`[{"name": "tool-dummy-tool-name-no-artifacts/repo1"}]`))
				} else if req.Method == http.MethodGet && req.URL.Path == "/api/v2.0/projects/tool-dummy-tool-name-no-artifacts/repositories/repo1/artifacts" {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write([]byte("[]"))
				} else {
					rw.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(rw, "Should not have been called, got method %s, URI %s", req.Method, req.RequestURI)
				}
			})
			return httptest.NewServer(mux)
		}},
		"One artifact": {expectedDeletes: 1, testServer: func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet && req.URL.Path == "/api/v2.0/projects/tool-dummy-tool-name-one-artifact/repositories" {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write([]byte(`[{"name": "tool-dummy-tool-name-one-artifact/repo1"}]`))
				} else if req.Method == http.MethodGet && req.URL.Path == "/api/v2.0/projects/tool-dummy-tool-name-one-artifact/repositories/repo1/artifacts" {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write([]byte(`[{"digest": "artifact1digest"}]`))
				} else if req.Method == http.MethodDelete && req.URL.Path == "/api/v2.0/projects/tool-dummy-tool-name-one-artifact/repositories/repo1/artifacts/artifact1digest" && numDeletes == 0 {
					rw.WriteHeader(http.StatusOK)
					numDeletes += 1
				} else {
					rw.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(rw, "Should not have been called, got method %s, URI %s (numDeletes=%d)", req.Method, req.RequestURI, numDeletes)
				}
			})
			return httptest.NewServer(mux)
		}},
		"Many artifacts": {expectedDeletes: 6, testServer: func() *httptest.Server {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet && req.URL.Path == "/api/v2.0/projects/tool-dummy-tool-name-many-artifacts/repositories" {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write([]byte(`[{"name": "tool-dummy-tool-name-many-artifacts/repo1"}, {"name": "tool-dummy-tool-name-many-artifacts/repo2"}]`))
				} else if req.Method == http.MethodGet && req.URL.Path == "/api/v2.0/projects/tool-dummy-tool-name-many-artifacts/repositories/repo1/artifacts" {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write([]byte(`[{"digest": "artifact1digest"}, {"digest": "artifact2digest"}, {"digest": "artifact3digest"}]`))
				} else if req.Method == http.MethodGet && req.URL.Path == "/api/v2.0/projects/tool-dummy-tool-name-many-artifacts/repositories/repo2/artifacts" {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write([]byte(`[{"digest": "artifact4digest"}, {"digest": "artifact5digest"}, {"digest": "artifact6digest"}]`))
				} else if req.Method == http.MethodDelete && regexp.MustCompile(`^/api/v2\.0/projects/tool-dummy-tool-name-many-artifacts/repositories/[^/]+/artifacts/[^/]+$`).MatchString(req.URL.Path) {
					rw.WriteHeader(http.StatusOK)
					numDeletes += 1
				} else {
					rw.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(rw, "Should not have been called, got method %s, URI %s (numDeletes=%d)", req.Method, req.RequestURI, numDeletes)
				}
			})
			return httptest.NewServer(mux)
		}},
	}

	for testName, testCase := range testCases {
		t.Run(testName, func(t *testing.T) {
			numDeletes = 0
			testServer := testCase.testServer()
			defer testServer.Close()
			testConfig := &harbor.ClientSetConfig{
				URL: testServer.URL,
			}
			testHarborClientSet, _ := harbor.NewClientSet(testConfig)
			api.Clients.Harbor = testHarborClientSet
			responseCode, response := Clean(&api, fmt.Sprintf("dummy-tool-name-%s", strings.ReplaceAll(strings.ToLower(testName), " ", "-")))
			if responseCode != 200 {
				t.Fatalf("I was expecting no errors, got return code %d, and response: %v", responseCode, (*response.(gen.ResponseMessages).Error)[0])
			}
			if numDeletes != testCase.expectedDeletes {
				t.Fatalf("I was expecting %d artifacts to be deleted, got %d", testCase.expectedDeletes, numDeletes)
			}
		})
	}
}

func TestQuotaReturnsQuota(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(rw http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && strings.HasPrefix(req.RequestURI, "/api/v2.0/projects") {
			// for CreateHarborProjectForTool
			rw.WriteHeader(http.StatusCreated)
		} else if req.Method == http.MethodGet && strings.HasPrefix(req.RequestURI, "/api/v2.0/projects/tool-dummy-tool/summary") {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write([]byte(`{"quota": {"hard": {"storage": 100}, "used": {"storage": 95}}}`))
		} else {
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(rw, "Should not have been called, got method %s, URI %s", req.Method, req.RequestURI)
		}
	})
	testServer := httptest.NewServer(mux)
	defer testServer.Close()
	testHarborConfig := &harbor.ClientSetConfig{
		URL: testServer.URL,
	}
	testHarborClientSet, _ := harbor.NewClientSet(testHarborConfig)
	api := BuildsApi{
		Clients: Clients{
			Harbor: testHarborClientSet,
		},
	}

	code, response := Quota(&api, "dummy-tool")

	if code != 200 {
		t.Fatalf("I was expecting a 200 response, got: %d", code)
	}

	quotaResponse := response.(gen.QuotaResponse)
	storageQuota := (*(*quotaResponse.Quota.Categories)[0].Items)[0]
	if *storageQuota.Limit != "100.00B" {
		t.Fatalf("Got unexpected quota limit, expected '%s', got '%s'", "100.00B", *storageQuota.Limit)
	}
	if *storageQuota.Used != "95.00B" {
		t.Fatalf("Got unexpected quota used, expected '%s', got '%s'", "95.00B", *storageQuota.Used)
	}
	if *storageQuota.Available != "5.00B" {
		t.Fatalf("Got unexpected quota available, expected '%s', got '%s'", "5.00B", *storageQuota.Available)
	}
	if *storageQuota.Capacity != "95%" {
		t.Fatalf("Got unexpected quota capacity, expected '%s', got '%s'", "95%", *storageQuota.Capacity)
	}
}
