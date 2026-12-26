// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package controller

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// Without the chart nothing overrides DefaultHostPrepImage, so it has to name an
// image that is published: the hostprep image of the release the chart ships.
func TestDefaultHostPrepImage(t *testing.T) {
	b, err := os.ReadFile("../../charts/daos-operator/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		AppVersion string `json:"appVersion"`
	}
	if err := yaml.Unmarshal(b, &chart); err != nil {
		t.Fatal(err)
	}
	if want := "ghcr.io/gluesys/daos-hostprep:" + chart.AppVersion; DefaultHostPrepImage != want {
		t.Errorf("DefaultHostPrepImage = %q, want %q (the chart's appVersion)", DefaultHostPrepImage, want)
	}
}
