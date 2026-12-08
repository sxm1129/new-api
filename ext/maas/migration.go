package maas

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// AllModels returns pointers to all MaaS P1–P6 GORM models in dependency order.
func AllModels() []any {
	return []any{
		&Organization{},
		&OrganizationMember{},
		&Project{},
		&ProjectMember{},
		&ModelProduct{},
		&CatalogModel{},
		&ModelRevision{},
		&EndpointBinding{},
		&CapabilityVerification{},
		&ProjectModelPolicy{},
		&ProjectKey{},
		&PriceRevision{},
		&BillingAccount{},
		&FundReservation{},
		&BudgetPeriod{},
		&BudgetHold{},
		&BillingOperation{},
		&LedgerEntry{},
		&Operation{},
		&OperationAttempt{},
		&IdempotencyKey{},
		&UsageEvent{},
		&ChargeRecord{},
		&OutboxEvent{},
		&PaymentEvent{},
		&Asset{},
		&OperationAsset{},
		&MonthlyStatement{},
		&VendorReconciliationBatch{},
		&VendorReconciliationItem{},
	}
}

// AllTableNames returns the explicit maas_* table names for all MaaS P1–P6 models.
func AllTableNames() []string {
	return []string{
		Organization{}.TableName(),
		OrganizationMember{}.TableName(),
		Project{}.TableName(),
		ProjectMember{}.TableName(),
		ModelProduct{}.TableName(),
		CatalogModel{}.TableName(),
		ModelRevision{}.TableName(),
		EndpointBinding{}.TableName(),
		CapabilityVerification{}.TableName(),
		ProjectModelPolicy{}.TableName(),
		ProjectKey{}.TableName(),
		PriceRevision{}.TableName(),
		BillingAccount{}.TableName(),
		FundReservation{}.TableName(),
		BudgetPeriod{}.TableName(),
		BudgetHold{}.TableName(),
		BillingOperation{}.TableName(),
		LedgerEntry{}.TableName(),
		Operation{}.TableName(),
		OperationAttempt{}.TableName(),
		IdempotencyKey{}.TableName(),
		UsageEvent{}.TableName(),
		ChargeRecord{}.TableName(),
		OutboxEvent{}.TableName(),
		PaymentEvent{}.TableName(),
		Asset{}.TableName(),
		OperationAsset{}.TableName(),
		MonthlyStatement{}.TableName(),
		VendorReconciliationBatch{}.TableName(),
		VendorReconciliationItem{}.TableName(),
	}
}

// MigrateMaaS idempotently creates or updates all 30 MaaS tables and verifies they exist.
// Intended to be executed serially by `new-api maas-migrate`, not on resident slave nodes.
func MigrateMaaS(db *gorm.DB) error {
	if db == nil {
		return errors.New("maas migration requires a non-nil *gorm.DB")
	}
	if err := db.AutoMigrate(AllModels()...); err != nil {
		return fmt.Errorf("auto-migrate maas tables: %w", err)
	}
	return VerifyMaaSSchema(db)
}

// VerifyMaaSSchema performs a strictly read-only check that all 30 MaaS tables and critical P2/P3/P6 columns exist.
// It never issues any DDL and is safe to invoke on resident nodes when MAAS_AUTO_MIGRATE=false.
func VerifyMaaSSchema(db *gorm.DB) error {
	if db == nil {
		return errors.New("maas schema verification requires a non-nil *gorm.DB")
	}
	migrator := db.Migrator()
	var missing []string
	for _, tableName := range AllTableNames() {
		if !migrator.HasTable(tableName) {
			missing = append(missing, tableName)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("maas schema not ready: missing tables: %s", strings.Join(missing, ", "))
	}

	requiredColumns := []struct {
		model  any
		table  string
		column string
	}{
		{&Organization{}, Organization{}.TableName(), "billing_account_id"},
		{&BillingAccount{}, BillingAccount{}.TableName(), "currency"},
		{&ModelRevision{}, ModelRevision{}.TableName(), "sale_price_revision_id"},
		{&EndpointBinding{}, EndpointBinding{}.TableName(), "cost_price_revision_id"},
		{&EndpointBinding{}, EndpointBinding{}.TableName(), "subsidy_approved"},
		{&EndpointBinding{}, EndpointBinding{}.TableName(), "max_cost_per_operation"},
		{&Operation{}, Operation{}.TableName(), "parent_operation_id"},
		{&OperationAttempt{}, OperationAttempt{}.TableName(), "submit_state"},
		{&OperationAttempt{}, OperationAttempt{}.TableName(), "provider_request_id"},
		{&OperationAttempt{}, OperationAttempt{}.TableName(), "provider_task_id"},
		{&Asset{}, Asset{}.TableName(), "storage_key"},
		{&Asset{}, Asset{}.TableName(), "duration_ms"},
		{&Asset{}, Asset{}.TableName(), "delivery_state"},
		{&OperationAsset{}, OperationAsset{}.TableName(), "asset_id"},
		{&MonthlyStatement{}, MonthlyStatement{}.TableName(), "business_timezone"},
		{&MonthlyStatement{}, MonthlyStatement{}.TableName(), "cutoff_watermark_at"},
		{&MonthlyStatement{}, MonthlyStatement{}.TableName(), "canonical_payload"},
		{&MonthlyStatement{}, MonthlyStatement{}.TableName(), "content_sha256"},
		{&VendorReconciliationBatch{}, VendorReconciliationBatch{}.TableName(), "import_batch_key"},
		{&VendorReconciliationItem{}, VendorReconciliationItem{}.TableName(), "approval_status"},
		{&VendorReconciliationItem{}, VendorReconciliationItem{}.TableName(), "adjustment_charge_record_id"},
	}
	var missingCols []string
	for _, req := range requiredColumns {
		if !migrator.HasColumn(req.model, req.column) {
			missingCols = append(missingCols, req.table+"."+req.column)
		}
	}
	if len(missingCols) > 0 {
		return fmt.Errorf("maas schema not ready: missing columns: %s", strings.Join(missingCols, ", "))
	}

	requiredIndexes := []struct {
		model any
		table string
		index string
	}{
		{&OperationAttempt{}, OperationAttempt{}.TableName(), "idx_maas_attempt_prov_req_id"},
		{&OperationAttempt{}, OperationAttempt{}.TableName(), "idx_maas_attempt_prov_task_id"},
		{&ChargeRecord{}, ChargeRecord{}.TableName(), "idx_maas_charge_created_at"},
		{&Operation{}, Operation{}.TableName(), "idx_maas_op_model_created"},
		{&VendorReconciliationBatch{}, VendorReconciliationBatch{}.TableName(), "idx_maas_vrb_unique_batch"},
	}
	var missingIndexes []string
	for _, req := range requiredIndexes {
		if !migrator.HasIndex(req.model, req.index) {
			missingIndexes = append(missingIndexes, req.table+"."+req.index)
		}
	}
	if len(missingIndexes) > 0 {
		return fmt.Errorf("maas schema not ready: missing indexes: %s", strings.Join(missingIndexes, ", "))
	}
	return nil
}
