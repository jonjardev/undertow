# Runs against a mock, so it needs no Google account: terraform test
mock_provider "google" {}

variables {
  project_id = "test-project"
  image      = "example/server:v1"
}

run "private_by_default" {
  command = plan
  assert {
    condition     = length(google_cloud_run_v2_service_iam_member.invoker) == 0
    error_message = "Nobody should have access unless listed."
  }
  assert {
    condition     = google_storage_bucket.media.public_access_prevention == "enforced"
    error_message = "The media bucket must never be public."
  }
  assert {
    condition     = google_sql_database_instance.main.deletion_protection && !google_storage_bucket.media.force_destroy
    error_message = "Data must be protected by default."
  }
}

run "refuses_to_go_public" {
  command = plan
  variables {
    invokers = ["allUsers"]
  }
  expect_failures = [var.invokers]
}
