package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"reflect"
)

// Rates are the prices of a plan of Neon, in USD, as decimal strings.
type Rates struct {
	ComputeCUHour         string `json:"compute_cu_hour"`
	StorageGBMonth        string `json:"storage_gb_month"`
	InstantRestoreGBMonth string `json:"instant_restore_gb_month"`
	SnapshotGBMonth       string `json:"snapshot_gb_month"`
	ObjectStorageGBMonth  string `json:"object_storage_gb_month"`
	PublicTransferGB      string `json:"public_transfer_gb"`
	// PublicTransferIncludedGB is free per project and month; the object storage's transfer counts toward it too.
	PublicTransferIncludedGB string `json:"public_transfer_included_gb"`
	PrivateTransferGB        string `json:"private_transfer_gb"`
	ExtraBranchMonth         string `json:"extra_branch_month"`
	// IncludedBranches is per project, the root branch among them.
	IncludedBranches             string `json:"included_branches"`
	FunctionsActiveCapacityHour  string `json:"functions_active_capacity_hour"`
	FunctionsWaitingCapacityHour string `json:"functions_waiting_capacity_hour"`
	FunctionsMillionInvocations  string `json:"functions_million_invocations"`
}

// DefaultRates are the published prices of Neon's usage-based plans (neon.com/pricing, November 2026).
var DefaultRates = map[string]Rates{
	"launch": {
		ComputeCUHour:                "0.106",
		StorageGBMonth:               "0.35",
		InstantRestoreGBMonth:        "0.20",
		SnapshotGBMonth:              "0.09",
		ObjectStorageGBMonth:         "0.023",
		PublicTransferGB:             "0.10",
		PublicTransferIncludedGB:     "500",
		PrivateTransferGB:            "0",
		ExtraBranchMonth:             "1.50",
		IncludedBranches:             "10",
		FunctionsActiveCapacityHour:  "0.10",
		FunctionsWaitingCapacityHour: "0.025",
		FunctionsMillionInvocations:  "0.60",
	},
	"scale": {
		ComputeCUHour:                "0.222",
		StorageGBMonth:               "0.35",
		InstantRestoreGBMonth:        "0.20",
		SnapshotGBMonth:              "0.09",
		ObjectStorageGBMonth:         "0.023",
		PublicTransferGB:             "0.10",
		PublicTransferIncludedGB:     "500",
		PrivateTransferGB:            "0.01",
		ExtraBranchMonth:             "1.50",
		IncludedBranches:             "25",
		FunctionsActiveCapacityHour:  "0.12",
		FunctionsWaitingCapacityHour: "0.03",
		FunctionsMillionInvocations:  "0.60",
	},
}

// prices are Rates parsed, each converted to the price of one unit of its metric as Neon reports it.
type prices struct {
	computeCUSecond         *big.Rat
	storageByteMonth        *big.Rat
	instantRestoreByteMonth *big.Rat
	snapshotByteMonth       *big.Rat
	objectStorageByteMonth  *big.Rat
	publicTransferByte      *big.Rat
	publicTransferIncluded  *big.Rat // bytes
	privateTransferByte     *big.Rat
	extraBranchHour         *big.Rat
	includedChildBranches   *big.Rat
	fnActiveMicrosecond     *big.Rat
	fnWaitingMicrosecond    *big.Rat
	fnInvocation            *big.Rat
}

// Neon's units: decimal GB, and a billing month of 744 hours whatever its length.
var (
	secondsPerHour      = big.NewRat(3600, 1)
	bytesPerGB          = big.NewRat(1_000_000_000, 1)
	hoursPerMonth       = big.NewRat(744, 1)
	microsecondsPerHour = big.NewRat(3_600_000_000, 1)
	million             = big.NewRat(1_000_000, 1)
)

func (r Rates) parse() (prices, error) {
	// Every field must be set: a rates file that misses one would price it at nothing.
	v := reflect.ValueOf(r)
	for i := range v.NumField() {
		if v.Field(i).String() == "" {
			tag := v.Type().Field(i).Tag.Get("json")
			return prices{}, fmt.Errorf("%s is missing", tag)
		}
	}
	var err error
	rat := func(name, s string, per *big.Rat) *big.Rat {
		x, ok := new(big.Rat).SetString(s)
		if !ok || x.Sign() < 0 {
			if err == nil {
				err = fmt.Errorf("%s: %q is not a non-negative decimal", name, s)
			}
			return new(big.Rat)
		}
		if per != nil {
			x.Quo(x, per)
		}
		return x
	}
	one := big.NewRat(1, 1)
	p := prices{
		computeCUSecond:         rat("compute_cu_hour", r.ComputeCUHour, secondsPerHour),
		storageByteMonth:        rat("storage_gb_month", r.StorageGBMonth, bytesPerGB),
		instantRestoreByteMonth: rat("instant_restore_gb_month", r.InstantRestoreGBMonth, bytesPerGB),
		snapshotByteMonth:       rat("snapshot_gb_month", r.SnapshotGBMonth, bytesPerGB),
		objectStorageByteMonth:  rat("object_storage_gb_month", r.ObjectStorageGBMonth, bytesPerGB),
		publicTransferByte:      rat("public_transfer_gb", r.PublicTransferGB, bytesPerGB),
		publicTransferIncluded:  new(big.Rat).Mul(rat("public_transfer_included_gb", r.PublicTransferIncludedGB, nil), bytesPerGB),
		privateTransferByte:     rat("private_transfer_gb", r.PrivateTransferGB, bytesPerGB),
		extraBranchHour:         rat("extra_branch_month", r.ExtraBranchMonth, hoursPerMonth),
		fnActiveMicrosecond:     rat("functions_active_capacity_hour", r.FunctionsActiveCapacityHour, microsecondsPerHour),
		fnWaitingMicrosecond:    rat("functions_waiting_capacity_hour", r.FunctionsWaitingCapacityHour, microsecondsPerHour),
		fnInvocation:            rat("functions_million_invocations", r.FunctionsMillionInvocations, million),
	}
	included := rat("included_branches", r.IncludedBranches, nil)
	if err == nil && (!included.IsInt() || included.Cmp(one) < 0) {
		err = fmt.Errorf("included_branches: %q is not a whole number of 1 or more", r.IncludedBranches)
	}
	// The metric counts the child branches; the root is one of the included.
	p.includedChildBranches = new(big.Rat).Sub(included, one)
	return p, err
}

// LoadRates returns DefaultRates with the plans of the JSON file at path, if any, in place of or beside them.
func LoadRates(path string) (map[string]prices, error) {
	all := make(map[string]Rates, len(DefaultRates))
	for k, v := range DefaultRates {
		all[k] = v
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var file map[string]Rates
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&file); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for k, v := range file {
			all[k] = v
		}
	}
	out := make(map[string]prices, len(all))
	for plan, r := range all {
		p, err := r.parse()
		if err != nil {
			return nil, fmt.Errorf("rates of %q: %w", plan, err)
		}
		out[plan] = p
	}
	return out, nil
}
