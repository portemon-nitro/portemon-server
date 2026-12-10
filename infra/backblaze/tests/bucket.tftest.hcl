# Credential-free plan checks for the independent backup bucket.
# The bucket name below is a synthetic mock fixture only; it is not an
# account value and must never be applied. The provider is mocked, so
# no B2 credentials or network access are required.
#
# Destruction protection is a lifecycle meta-argument: terraform test
# cannot read it, so its presence is verified by configuration review
# rather than asserted here.

mock_provider "b2" {}

# Computed identifiers are unknown during a plan, so the bucket gets
# synthetic plan-time IDs. Assertions still compare the declared
# wiring; only the identity values are fixed.
override_resource {
  target          = b2_bucket.backups
  override_during = plan
  values = {
    id        = "synthetic-bucket-id"
    bucket_id = "synthetic-bucket-id"
  }
}

variables {
  bucket_name = "portemon-backup-test"
}

run "private_bucket_with_hidden_version_cleanup" {
  command = plan

  assert {
    condition     = b2_bucket.backups.bucket_name == var.bucket_name
    error_message = "bucket must use the supplied bucket name"
  }

  assert {
    condition     = b2_bucket.backups.bucket_type == "allPrivate"
    error_message = "backup bucket must be private"
  }

  assert {
    condition     = length(b2_bucket.backups.lifecycle_rules) >= 1 && anytrue([for rule in b2_bucket.backups.lifecycle_rules : rule.days_from_hiding_to_deleting == 1 && rule.file_name_prefix == ""])
    error_message = "hidden prior versions must be deleted one day after hiding, across the whole bucket"
  }

  assert {
    condition     = !anytrue([for rule in b2_bucket.backups.lifecycle_rules : try(rule.days_from_uploading_to_hiding, null) != null && rule.days_from_uploading_to_hiding > 0])
    error_message = "current (visible) objects must not age into hiding or expiry"
  }

  assert {
    condition     = !anytrue([for cfg in b2_bucket.backups.file_lock_configuration : cfg.is_file_lock_enabled == true])
    error_message = "default Object Lock retention must stay disabled so restic lock/prune remains operable"
  }

  assert {
    condition     = output.bucket_name == var.bucket_name && output.bucket_id == "synthetic-bucket-id"
    error_message = "outputs must expose only the non-secret bucket name and ID"
  }
}

run "empty_bucket_name_rejected" {
  command = plan

  variables {
    bucket_name = ""
  }

  expect_failures = [var.bucket_name]
}
