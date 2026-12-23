terraform {
  required_version = ">= 1.11" # write-only arguments keep secrets out of state

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.7"
    }
  }

  # State is local for now. For a team, keep it in a versioned bucket:
  # backend "gcs" { bucket = "…" }
}

provider "google" {
  project = var.project_id
  region  = var.region
}
