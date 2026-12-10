# Non-secret inputs for the independent backup bucket.

variable "bucket_name" {
  type        = string
  description = "Name of the private B2 bucket holding encrypted backups. Chosen in the operator's Backblaze account; never a credential."

  validation {
    condition     = length(trimspace(var.bucket_name)) > 0
    error_message = "bucket_name must not be empty."
  }
}
