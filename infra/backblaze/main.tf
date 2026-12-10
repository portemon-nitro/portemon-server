# Independent backup root: one private Backblaze B2 bucket for
# encrypted restic backups. This stack is deliberately separate
# from host provisioning: its local state is exported to the
# operator's recovery kit, and recovery from this bucket needs no
# access to the application host.

terraform {
  required_version = "1.17.3"

  required_providers {
    b2 = {
      source  = "Backblaze/b2"
      version = "0.14.0"
    }
  }
}

# Authentication arrives through the provider's supported environment
# variables (B2_APPLICATION_KEY_ID / B2_APPLICATION_KEY), never through
# variables or outputs, so no secret enters state from this root.
provider "b2" {}

resource "b2_bucket" "backups" {
  bucket_name = var.bucket_name
  bucket_type = "allPrivate"

  # Cleanup applies only to hidden prior versions: superseded objects
  # are deleted one day after hiding. Current (visible) objects never
  # expire by age; restic decides which content is still needed.
  lifecycle_rules {
    file_name_prefix             = ""
    days_from_hiding_to_deleting = 1
  }

  lifecycle {
    prevent_destroy = true
  }
}
