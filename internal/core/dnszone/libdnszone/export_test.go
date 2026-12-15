package libdnszone

// DigitalOceanOver wraps inner like the DigitalOcean factory wraps the
// libdns/digitalocean provider, so tests can run the driver over a fake.
func DigitalOceanOver(inner Provider) Provider { return &digitalOceanProvider{inner: inner} }
