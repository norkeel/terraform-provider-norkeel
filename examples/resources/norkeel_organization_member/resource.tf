# The person has no access until they sign in to the Bridge with this address and accept.
resource "norkeel_organization_member" "ops" {
  email = "ops@example.com"
  role  = "admin"
}
