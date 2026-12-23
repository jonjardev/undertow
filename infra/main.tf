resource "google_project_service" "api" {
  for_each = toset([
    "artifactregistry.googleapis.com",
    "cloudbuild.googleapis.com",
    "run.googleapis.com",
    "secretmanager.googleapis.com",
    "sqladmin.googleapis.com",
  ])
  service            = each.value
  disable_on_destroy = false # other things in the project may use them
}

resource "google_artifact_registry_repository" "app" {
  repository_id = "undertow"
  location      = var.region
  format        = "DOCKER"
  depends_on    = [google_project_service.api]
}

# --- Audio -------------------------------------------------------------------

resource "google_storage_bucket" "media" {
  name                        = "${var.project_id}-undertow-media"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced" # only the app reads it, behind signed links
  force_destroy               = !var.protect_data
}

# --- Database ----------------------------------------------------------------

resource "google_sql_database_instance" "main" {
  name                = "undertow"
  region              = var.region
  database_version    = "POSTGRES_17"
  deletion_protection = var.protect_data

  settings {
    edition               = "ENTERPRISE"
    tier                  = "db-f1-micro" # smallest shared-core size; no SLA
    disk_size             = 10
    disk_autoresize_limit = 20
    connector_enforcement = "REQUIRED" # authenticated Cloud SQL connections only

    ip_configuration {
      ipv4_enabled = true # no authorized networks, so nothing can dial in directly
    }

    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = false
    }
  }

  depends_on = [google_project_service.api]
}

resource "google_sql_database" "app" {
  name     = "undertow"
  instance = google_sql_database_instance.main.name
}

resource "google_sql_user" "app" {
  name                = "undertow"
  instance            = google_sql_database_instance.main.name
  password_wo         = ephemeral.random_password.secret["db-password"].result
  password_wo_version = var.secret_version
}

# --- Secrets -----------------------------------------------------------------

# Ephemeral values and write-only arguments never reach the state file.
ephemeral "random_password" "secret" {
  for_each = local.secrets
  length   = 48
  special  = false
}

locals {
  secrets = toset(["db-password", "signing-key"])
}

resource "google_secret_manager_secret" "app" {
  for_each  = local.secrets
  secret_id = "undertow-${each.value}"
  replication {
    auto {}
  }
  depends_on = [google_project_service.api]
}

resource "google_secret_manager_secret_version" "app" {
  for_each               = local.secrets
  secret                 = google_secret_manager_secret.app[each.value].id
  secret_data_wo         = ephemeral.random_password.secret[each.value].result
  secret_data_wo_version = var.secret_version
}

# --- Identity: only what the app needs ---------------------------------------

resource "google_service_account" "app" {
  account_id   = "undertow-app"
  display_name = "Undertow app"
}

resource "google_storage_bucket_iam_member" "app" {
  bucket = google_storage_bucket.media.name
  role   = "roles/storage.objectUser"
  member = google_service_account.app.member
}

resource "google_project_iam_member" "sql" {
  project = var.project_id
  role    = "roles/cloudsql.client"
  member  = google_service_account.app.member
}

resource "google_secret_manager_secret_iam_member" "app" {
  for_each  = local.secrets
  secret_id = google_secret_manager_secret.app[each.value].id
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.app.member
}

# --- App ---------------------------------------------------------------------

resource "google_cloud_run_v2_service" "app" {
  name                = "undertow"
  location            = var.region
  deletion_protection = false # holds no data

  template {
    service_account = google_service_account.app.email
    timeout         = "900s" # large uploads on slow connections

    scaling {
      min_instance_count = var.min_instances
      max_instance_count = 2 # caps the bill and database connections
    }

    volumes {
      name = "cloudsql"
      cloud_sql_instance {
        instances = [google_sql_database_instance.main.connection_name]
      }
    }

    containers {
      image = var.image
      args  = ["-workers=1", "-max-upload-mb=200"]

      ports {
        name           = "h2c" # HTTP/2 to the container lifts the 32 MiB request limit
        container_port = 8080
      }

      resources {
        # Temporary files live in memory on Cloud Run: a 200 MB source plus up
        # to 600 MB of output for a three-hour track.
        limits            = { cpu = "1", memory = "2Gi" }
        cpu_idle          = false # transcodes run after the upload request has ended
        startup_cpu_boost = true
      }

      volume_mounts {
        name       = "cloudsql"
        mount_path = "/cloudsql"
      }

      env {
        name  = "MEDIA_BUCKET"
        value = google_storage_bucket.media.name
      }
      env {
        name  = "DATABASE_URL"
        value = "postgres://${google_sql_user.app.name}@/${google_sql_database.app.name}?host=/cloudsql/${google_sql_database_instance.main.connection_name}"
      }
      dynamic "env" {
        for_each = {
          PGPASSWORD           = "db-password"
          UNDERTOW_SIGNING_KEY = "signing-key"
        }
        content {
          name = env.key
          value_source {
            secret_key_ref {
              secret = google_secret_manager_secret.app[env.value].secret_id
              # Pinned, so rotating a secret rolls out a new revision.
              version = google_secret_manager_secret_version.app[env.value].version
            }
          }
        }
      }
    }
  }

  depends_on = [
    google_project_service.api,
    google_project_iam_member.sql,
    google_secret_manager_secret_iam_member.app,
    google_storage_bucket_iam_member.app,
  ]
}

resource "google_cloud_run_v2_service_iam_member" "invoker" {
  for_each = toset(var.invokers)
  name     = google_cloud_run_v2_service.app.name
  location = var.region
  role     = "roles/run.invoker"
  member   = each.value
}
