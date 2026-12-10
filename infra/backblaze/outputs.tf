# Non-secret operating identifiers for the backup runbook.

output "bucket_name" {
  description = "Name of the private backup bucket."
  value       = b2_bucket.backups.bucket_name
}

output "bucket_id" {
  description = "Provider bucket ID of the backup bucket."
  value       = b2_bucket.backups.bucket_id
}
