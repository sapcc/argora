// SPDX-FileCopyrightText: 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	"github.com/sapcc/go-netbox-go/models"

	argorav1alpha1 "github.com/sapcc/argora/api/v1alpha1"
)

func TestGenerateIPPoolName(t *testing.T) {
	tests := []struct {
		name         string
		vlan         string
		site         string
		region       string
		role         string
		nameOverride string
		want         string
		wantError    string
	}{
		{
			name: "legacy compute first pool",
			vlan: "CC Compute1 K8s Peering",
			want: "compute-a0-eu-central-1",
		},
		{
			name: "legacy compute second pool",
			vlan: "CC Compute2 K8s Peering",
			want: "compute-a1-eu-central-1",
		},
		{
			name: "legacy uppercase compute",
			vlan: "INFRA_COMPUTE1-NODE",
			want: "compute-a0-eu-central-1",
		},
		{
			name: "KVM first pool",
			vlan: "INFRA_KVM_a0-TRANSIT",
			want: "compute-a0-eu-central-1",
		},
		{
			name: "KVM hyphen separator",
			vlan: "INFRA_KVM-a0-TRANSIT",
			want: "compute-a0-eu-central-1",
		},
		{
			name: "KVM hyphen before KVM",
			vlan: "INFRA-KVM_a0-TRANSIT",
			want: "compute-a0-eu-central-1",
		},
		{
			name: "KVM hyphens at both separators",
			vlan: "INFRA-KVM-a0-TRANSIT",
			want: "compute-a0-eu-central-1",
		},
		{
			name: "KVM hyphens case insensitive",
			vlan: "infra-kvm-A0-transit",
			want: "compute-a0-eu-central-1",
		},
		{
			name:      "KVM hyphen before KVM AZ mismatch",
			vlan:      "INFRA-KVM_b0-TRANSIT",
			wantError: `VLAN "INFRA-KVM_b0-TRANSIT" availability zone "b" does not match site "eu-central-1a"`,
		},
		{
			name: "KVM hyphen second pool",
			vlan: "INFRA_KVM-b1-TRANSIT",
			site: "eu-central-1b",
			want: "compute-b1-eu-central-1",
		},
		{
			name:      "KVM hyphen AZ mismatch",
			vlan:      "INFRA_KVM-b0-TRANSIT",
			wantError: `VLAN "INFRA_KVM-b0-TRANSIT" availability zone "b" does not match site "eu-central-1a"`,
		},
		{
			name: "KVM second pool in another AZ",
			vlan: "INFRA_KVM_b1-TRANSIT",
			site: "eu-central-1b",
			want: "compute-b1-eu-central-1",
		},
		{
			name: "KVM case insensitive",
			vlan: "infra_kvm_A0-transit",
			want: "compute-a0-eu-central-1",
		},
		{
			name: "KVM multi-digit index",
			vlan: "INFRA_KVM_a12-TRANSIT",
			want: "compute-a12-eu-central-1",
		},
		{
			name: "KVM leading zeros normalized",
			vlan: "INFRA_KVM_a01-TRANSIT",
			want: "compute-a1-eu-central-1",
		},
		{
			name:   "region normalized",
			vlan:   "INFRA_KVM_a0-TRANSIT",
			region: "EU-CENTRAL-1",
			want:   "compute-a0-eu-central-1",
		},
		{
			name:      "KVM AZ mismatch",
			vlan:      "INFRA_KVM_b0-TRANSIT",
			wantError: `VLAN "INFRA_KVM_b0-TRANSIT" availability zone "b" does not match site "eu-central-1a"`,
		},
		{
			name:      "KVM overflowing index",
			vlan:      "INFRA_KVM_a999999999999999999999999999999-TRANSIT",
			wantError: "invalid compute index in VLAN",
		},
		{
			name: "unrecognized VLAN fallback",
			vlan: "INFRA_KVM01-NODE",
			want: "compute-eu-central-1a",
		},
		{
			name: "KVM requires exact convention",
			vlan: "OTHER_INFRA_KVM_a0-TRANSIT",
			want: "compute-eu-central-1a",
		},
		{
			name: "non-compute role fallback",
			vlan: "INFRA_KVM_a0-TRANSIT",
			role: "management",
			want: "compute-eu-central-1a",
		},
		{
			name: "compute role substring preserved",
			vlan: "INFRA_KVM_a0-TRANSIT",
			role: "test-" + ComputeTransitPrefixRoleName,
			want: "compute-a0-eu-central-1",
		},
		{
			name:         "override precedes KVM AZ validation",
			vlan:         "INFRA_KVM_b0-TRANSIT",
			nameOverride: "explicit-pool",
			want:         "explicit-pool",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.site == "" {
				tt.site = "eu-central-1a"
			}
			if tt.region == "" {
				tt.region = "eu-central-1"
			}
			if tt.role == "" {
				tt.role = ComputeTransitPrefixRoleName
			}

			selector := &argorav1alpha1.IPPoolSelector{
				NamePrefix:   "compute",
				NameOverride: tt.nameOverride,
				Region:       tt.region,
			}
			prefix := &models.Prefix{
				Role: models.Role{Slug: tt.role},
				Site: models.Site{Slug: tt.site},
				Vlan: models.NestedVLAN{Name: tt.vlan},
			}

			got, err := generateIPPoolName(selector, prefix)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("expected error containing %q, got %v", tt.wantError, err)
				}
				if got != "" {
					t.Fatalf("expected empty name on error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("expected pool name %q, got %q", tt.want, got)
			}
		})
	}
}
