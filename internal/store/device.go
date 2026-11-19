package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

type Device struct {
	ID             int64
	Name           string
	Kind           string
	Notes          string
	Vendor         string
	Source         string
	ParentDeviceID *int64
	ProxmoxVMID    *int64
	WGPubKey       *string
	Icon           string
	Reviewed       bool
	Model          string
	Function       string
	// UpstreamMissingSince is when the integration that created the device
	// (Proxmox, WireGuard) stopped listing it; nil while it is listed. Only
	// ReconcileUpstream writes it, so the edit form cannot clear it.
	UpstreamMissingSince *string
}

type Iface struct {
	ID       int64
	DeviceID int64
	MAC      *string
	Hostname *string
}

type IPRow struct {
	ID       int64
	IP       string
	SubnetID int64
	Kind     string
	// Source is the integration that created the assignment and may remove
	// it again, or "" for the user's own (see SyncIntegrationIPs).
	Source string
}

type IPInfo struct {
	IP   string
	Kind string
	// SubnetID is the subnet the address is assigned in. ListDevices fills
	// it, so the device list can filter by subnet and spot an address two
	// devices hold in the same subnet.
	SubnetID int64
}

type DeviceRow struct {
	Device
	IPs      []IPInfo
	MACs     []string
	Online   bool
	LastSeen *string
	TagNames []string
}

const deviceCols = `id,name,kind,notes,vendor,source,parent_device_id,proxmox_vmid,wg_pubkey,icon,reviewed,model,function,upstream_missing_since`

func scanDevice(row interface{ Scan(...any) error }) (Device, error) {
	var d Device
	err := row.Scan(&d.ID, &d.Name, &d.Kind, &d.Notes, &d.Vendor, &d.Source,
		&d.ParentDeviceID, &d.ProxmoxVMID, &d.WGPubKey, &d.Icon, &d.Reviewed, &d.Model, &d.Function, &d.UpstreamMissingSince)
	return d, err
}

func (s *Store) CreateDevice(ctx context.Context, d Device) (int64, error) {
	// Scan-discovered devices start unreviewed; anything from a named source
	// (manual/proxmox/wireguard/pihole) is reviewed on creation.
	reviewed := d.Source != "scan"
	return s.insertReturningID(ctx, `INSERT INTO device (name,kind,notes,vendor,source,parent_device_id,proxmox_vmid,wg_pubkey,icon,reviewed,model,function)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.Name, d.Kind, d.Notes, d.Vendor, d.Source, d.ParentDeviceID, d.ProxmoxVMID, d.WGPubKey, d.Icon, reviewed, d.Model, d.Function)
}

func (s *Store) GetDevice(ctx context.Context, id int64) (Device, error) {
	return scanDevice(s.queryRow(ctx, `SELECT `+deviceCols+` FROM device WHERE id=?`, id))
}

func (s *Store) UpdateDevice(ctx context.Context, d Device) error {
	// Editing a device counts as reviewing it.
	_, err := s.exec(ctx, `UPDATE device SET name=?,kind=?,notes=?,vendor=?,source=?,
		parent_device_id=?,proxmox_vmid=?,wg_pubkey=?,icon=?,reviewed=TRUE,model=?,function=? WHERE id=?`,
		d.Name, d.Kind, d.Notes, d.Vendor, d.Source,
		d.ParentDeviceID, d.ProxmoxVMID, d.WGPubKey, d.Icon, d.Model, d.Function, d.ID)
	return err
}

func (s *Store) SetDeviceReviewed(ctx context.Context, id int64, reviewed bool) error {
	_, err := s.exec(ctx, `UPDATE device SET reviewed=? WHERE id=?`, reviewed, id)
	return err
}

func (s *Store) DeleteDevice(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `DELETE FROM device WHERE id=?`, id)
	return err
}

func (s *Store) AddIface(ctx context.Context, deviceID int64, mac, hostname *string) (int64, error) {
	return s.insertReturningID(ctx, `INSERT INTO iface (device_id,mac,hostname) VALUES (?,?,?)`,
		deviceID, mac, hostname)
}

func (s *Store) ListIfaces(ctx context.Context, deviceID int64) ([]Iface, error) {
	rows, err := s.query(ctx, `SELECT id,device_id,mac,hostname FROM iface WHERE device_id=?`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Iface
	for rows.Next() {
		var i Iface
		if err := rows.Scan(&i.ID, &i.DeviceID, &i.MAC, &i.Hostname); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// findDeviceID runs a query selecting one device id, reporting ok=false when
// no row matches.
func (s *Store) findDeviceID(ctx context.Context, q string, args ...any) (int64, bool, error) {
	var id int64
	err := s.queryRow(ctx, q, args...).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return id, true, nil
}

// FindProxmoxNode finds the device the Proxmox sync created for a cluster
// node, which it tells apart from guests by the absent VMID. The sync records
// the node's Proxmox name in the proxmox_node custom field so the user can
// rename the device; a node without that field (created before it existed)
// is matched by its device name.
func (s *Store) FindProxmoxNode(ctx context.Context, name string) (int64, bool, error) {
	return s.findDeviceID(ctx, `SELECT id FROM device d
		WHERE source='proxmox' AND proxmox_vmid IS NULL AND (
			EXISTS (SELECT 1 FROM custom_field cf WHERE cf.device_id=d.id AND cf.key='proxmox_node' AND cf.value=?)
			OR (name=? AND NOT EXISTS (SELECT 1 FROM custom_field cf WHERE cf.device_id=d.id AND cf.key='proxmox_node')))
		ORDER BY id LIMIT 1`, name, name)
}

// FindProxmoxGuest finds the device the Proxmox sync created for a guest.
func (s *Store) FindProxmoxGuest(ctx context.Context, vmid int64) (int64, bool, error) {
	return s.findDeviceID(ctx, `SELECT id FROM device WHERE proxmox_vmid=? AND source='proxmox'`, vmid)
}

// SetProxmoxGuestParent points a guest at the node it runs on, but only when
// the guest has no parent or its parent is a Proxmox node device (so a guest
// migrated between nodes follows it). A parent the user picked outside the
// Proxmox nodes is left alone. Unlike UpdateDevice it touches no other column
// and does not mark the device reviewed.
func (s *Store) SetProxmoxGuestParent(ctx context.Context, guestID, nodeID int64) error {
	_, err := s.exec(ctx, `UPDATE device SET parent_device_id=?
		WHERE id=? AND (parent_device_id IS NULL OR parent_device_id IN
			(SELECT id FROM device WHERE source='proxmox' AND proxmox_vmid IS NULL))`,
		nodeID, guestID)
	return err
}

// FindDeviceByWGPubKey finds the device carrying a WireGuard public key.
func (s *Store) FindDeviceByWGPubKey(ctx context.Context, pubkey string) (int64, bool, error) {
	return s.findDeviceID(ctx, `SELECT id FROM device WHERE wg_pubkey=?`, pubkey)
}

func (s *Store) FindIfaceByMAC(ctx context.Context, mac string) (Iface, bool, error) {
	var i Iface
	err := s.queryRow(ctx, `SELECT id,device_id,mac,hostname FROM iface WHERE mac=?`, mac).
		Scan(&i.ID, &i.DeviceID, &i.MAC, &i.Hostname)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return i, false, nil
		}
		return i, false, err
	}
	return i, true, nil
}

// AdoptDiscoveredIface moves an interface to toDeviceID when the device that
// holds it was created by discovery (scan or a DHCP source) and the user has not
// reviewed it. An integration that knows better what the interface belongs to
// (a Proxmox guest recognised by its MAC) uses this to merge the two devices.
//
// moved is false, and nothing changes, when the owner does not qualify: a
// reviewed device is the user's, and the sync must not take from it. When the
// move leaves the old device with no interface and nothing the user added (no
// notes, tags, links, custom fields or children), that device is deleted and
// removed reports it; its events are re-pointed at toDeviceID first, since
// they were about the interface that just moved. It all runs in one
// transaction.
func (s *Store) AdoptDiscoveredIface(ctx context.Context, ifaceID, toDeviceID int64) (moved, removed bool, err error) {
	err = s.withTx(ctx, func(c conn) error {
		var fromID int64
		if err := c.QueryRowContext(ctx, s.dialect.rebind(`SELECT device_id FROM iface WHERE id=?`),
			ifaceID).Scan(&fromID); err != nil {
			return err
		}
		res, err := s.execOn(ctx, c, `UPDATE iface SET device_id=? WHERE id=? AND device_id IN
			(SELECT id FROM device WHERE id=? AND source IN ('scan','pihole','adguard','opnsense') AND reviewed=FALSE)`,
			toDeviceID, ifaceID, fromID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		moved = true
		const empty = `id=? AND notes='' AND reviewed=FALSE
			AND NOT EXISTS (SELECT 1 FROM iface WHERE device_id=device.id)
			AND NOT EXISTS (SELECT 1 FROM device_tag WHERE device_id=device.id)
			AND NOT EXISTS (SELECT 1 FROM device_link WHERE device_id=device.id)
			AND NOT EXISTS (SELECT 1 FROM custom_field WHERE device_id=device.id)
			AND NOT EXISTS (SELECT 1 FROM device ch WHERE ch.parent_device_id=device.id)`
		if _, err := s.execOn(ctx, c, `UPDATE event SET device_id=? WHERE device_id=?
			AND EXISTS (SELECT 1 FROM device WHERE `+empty+`)`, toDeviceID, fromID, fromID); err != nil {
			return err
		}
		res, err = s.execOn(ctx, c, `DELETE FROM device WHERE `+empty, fromID)
		if err != nil {
			return err
		}
		if n, err = res.RowsAffected(); err != nil {
			return err
		}
		removed = n > 0
		return nil
	})
	return moved, removed, err
}

func (s *Store) FindIfaceByIP(ctx context.Context, subnetID int64, ip string) (Iface, bool, error) {
	var i Iface
	err := s.queryRow(ctx, `SELECT f.id,f.device_id,f.mac,f.hostname FROM iface f
		JOIN ip_assignment a ON a.iface_id=f.id WHERE a.subnet_id=? AND a.ip=?`, subnetID, ip).
		Scan(&i.ID, &i.DeviceID, &i.MAC, &i.Hostname)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return i, false, nil
		}
		return i, false, err
	}
	return i, true, nil
}

func (s *Store) AssignIP(ctx context.Context, ifaceID, subnetID int64, ip, kind string) (int64, error) {
	return s.insertReturningID(ctx, `INSERT INTO ip_assignment (iface_id,subnet_id,ip,kind) VALUES (?,?,?,?)`,
		ifaceID, subnetID, ip, kind)
}

// RemoveIfaceIPsInSubnetExcept retires an iface's stale DHCP IP assignments
// in a subnet, keeping only keepIP. Used when a MAC-matched iface is observed
// on a new IP so the old IP no longer lingers in the subnet occupancy/grid.
// Only kind='dhcp' rows are removed: a user-assigned static IP on the same
// iface must survive a DHCP renewal to a different address.
func (s *Store) RemoveIfaceIPsInSubnetExcept(ctx context.Context, ifaceID, subnetID int64, keepIP string) error {
	_, err := s.exec(ctx, `DELETE FROM ip_assignment WHERE iface_id=? AND subnet_id=? AND ip<>? AND kind='dhcp'`,
		ifaceID, subnetID, keepIP)
	return err
}

// RetireDHCPAddressIfMovedElsewhere deletes ifaceID's DHCP address ip in
// subnetID, for a device the scanner has found moved to another subnet; it
// reports whether the row went. The row stays when it is static (a person's
// or a reservation's decision) or when the iface holds no address in another
// subnet, as a moved device does.
func (s *Store) RetireDHCPAddressIfMovedElsewhere(ctx context.Context, ifaceID, subnetID int64, ip string) (bool, error) {
	res, err := s.exec(ctx, `DELETE FROM ip_assignment
		WHERE iface_id=? AND subnet_id=? AND ip=? AND kind='dhcp'
		AND EXISTS (SELECT 1 FROM ip_assignment o WHERE o.iface_id=? AND o.subnet_id<>?)`,
		ifaceID, subnetID, ip, ifaceID, subnetID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ClaimDHCPLease records that a DHCP server has leased ip to ifaceID, which
// makes every other DHCP claim involving either side stale: the iface's other
// DHCP addresses in the subnet (it moved) and other ifaces' DHCP assignments
// of the same address (it was handed on). Both are deleted in one transaction
// so the address never ends up claimed twice. Static rows are user or
// reservation decisions and are left alone.
func (s *Store) ClaimDHCPLease(ctx context.Context, ifaceID, subnetID int64, ip string) error {
	return s.withTx(ctx, func(c conn) error {
		if _, err := s.execOn(ctx, c, `DELETE FROM ip_assignment
			WHERE iface_id=? AND subnet_id=? AND ip<>? AND kind='dhcp'`,
			ifaceID, subnetID, ip); err != nil {
			return err
		}
		_, err := s.execOn(ctx, c, `DELETE FROM ip_assignment
			WHERE iface_id<>? AND subnet_id=? AND ip=? AND kind='dhcp'`,
			ifaceID, subnetID, ip)
		return err
	})
}

// UpsertIPAssignment assigns ip to (ifaceID, subnetID) idempotently: it
// inserts the row if absent, otherwise updates its kind. This lets a Pi-hole
// reservation upgrade an existing dhcp assignment to static without creating a
// duplicate row.
func (s *Store) UpsertIPAssignment(ctx context.Context, ifaceID, subnetID int64, ip, kind string) error {
	return s.UpsertIPAssignmentFrom(ctx, ifaceID, subnetID, ip, kind, "")
}

// UpsertIPAssignmentFrom is UpsertIPAssignment for an integration: a row it
// inserts is labelled with source. An existing row keeps its label, so an
// address the user (or another integration) recorded stays theirs.
func (s *Store) UpsertIPAssignmentFrom(ctx context.Context, ifaceID, subnetID int64, ip, kind, source string) error {
	var id int64
	err := s.queryRow(ctx,
		`SELECT id FROM ip_assignment WHERE iface_id=? AND subnet_id=? AND ip=?`,
		ifaceID, subnetID, ip).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_, err = s.exec(ctx,
				`INSERT INTO ip_assignment (iface_id,subnet_id,ip,kind,source) VALUES (?,?,?,?,?)`,
				ifaceID, subnetID, ip, kind, source)
			return err
		}
		return err
	}
	// Never downgrade a static assignment to dhcp: a user (or a reservation)
	// marked this IP static, and a dhcp-lease observation must not clobber it.
	_, err = s.exec(ctx,
		`UPDATE ip_assignment SET kind=? WHERE id=? AND NOT (kind='static' AND ?='dhcp')`,
		kind, id, kind)
	return err
}

// SetIfaceMACIfEmpty gives an interface that has no MAC the one an
// integration saw at its address. It changes nothing when the interface
// already has a MAC or another interface holds this one, and reports whether
// it filled it.
func (s *Store) SetIfaceMACIfEmpty(ctx context.Context, ifaceID int64, mac string) (bool, error) {
	res, err := s.exec(ctx, `UPDATE iface SET mac=? WHERE id=? AND (mac IS NULL OR mac='')
		AND NOT EXISTS (SELECT 1 FROM iface o WHERE o.mac=?)`, mac, ifaceID, mac)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetIfaceHostnameIfEmpty sets the interface hostname only when it is not
// already set, so an integration never clobbers a user- or scan-provided name.
func (s *Store) SetIfaceHostnameIfEmpty(ctx context.Context, ifaceID int64, hostname string) error {
	_, err := s.exec(ctx,
		`UPDATE iface SET hostname=? WHERE id=? AND (hostname IS NULL OR hostname='')`,
		hostname, ifaceID)
	return err
}

func (s *Store) ListIPs(ctx context.Context, ifaceID int64) ([]IPRow, error) {
	rows, err := s.query(ctx, `SELECT id,ip,subnet_id,kind,source FROM ip_assignment WHERE iface_id=?`, ifaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IPRow
	for rows.Next() {
		var r IPRow
		if err := rows.Scan(&r.ID, &r.IP, &r.SubnetID, &r.Kind, &r.Source); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListDevices returns every device with its interfaces, IPs, online state and
// tag names.
//
// It runs a fixed five queries regardless of how many devices exist. The
// obvious shape — walk the devices and ask for each one's interfaces, IPs,
// status and tags — costs four queries per device, which is barely noticeable
// against a local SQLite file and very noticeable against a database one
// network hop away. This backs the dashboard, the device list and the subnet
// grid, so it is worth the assembly code below.
func (s *Store) ListDevices(ctx context.Context) ([]DeviceRow, error) {
	devRows, err := s.query(ctx, `SELECT `+deviceCols+` FROM device ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer devRows.Close()
	var out []DeviceRow
	byID := make(map[int64]int) // device id -> index in out
	for devRows.Next() {
		d, err := scanDevice(devRows)
		if err != nil {
			return nil, err
		}
		byID[d.ID] = len(out)
		out = append(out, DeviceRow{Device: d})
	}
	if err := devRows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}

	// MACs, in interface order per device.
	if err := s.eachRow(ctx,
		`SELECT device_id, mac FROM iface WHERE mac IS NOT NULL ORDER BY device_id, id`,
		func(rows *sql.Rows) error {
			var devID int64
			var mac string
			if err := rows.Scan(&devID, &mac); err != nil {
				return err
			}
			if i, ok := byID[devID]; ok {
				out[i].MACs = append(out[i].MACs, mac)
			}
			return nil
		}); err != nil {
		return nil, err
	}

	// IPs, ordered by interface then assignment so the list matches what a
	// per-device walk produced.
	if err := s.eachRow(ctx,
		`SELECT f.device_id, a.ip, a.kind, a.subnet_id FROM ip_assignment a
			JOIN iface f ON f.id=a.iface_id
			ORDER BY f.device_id, f.id, a.id`,
		func(rows *sql.Rows) error {
			var devID int64
			var ip IPInfo
			if err := rows.Scan(&devID, &ip.IP, &ip.Kind, &ip.SubnetID); err != nil {
				return err
			}
			if i, ok := byID[devID]; ok {
				out[i].IPs = append(out[i].IPs, ip)
			}
			return nil
		}); err != nil {
		return nil, err
	}

	// A device is online if any of its interfaces is, and its last-seen is the
	// latest across them. The timestamps are RFC3339, so comparing them as
	// strings orders them chronologically.
	if err := s.eachRow(ctx,
		`SELECT f.device_id, st.online, st.last_seen FROM iface_status st
			JOIN iface f ON f.id=st.iface_id`,
		func(rows *sql.Rows) error {
			var devID int64
			var online bool
			var lastSeen *string
			if err := rows.Scan(&devID, &online, &lastSeen); err != nil {
				return err
			}
			i, ok := byID[devID]
			if !ok {
				return nil
			}
			if online {
				out[i].Online = true
			}
			if lastSeen != nil && (out[i].LastSeen == nil || *lastSeen > *out[i].LastSeen) {
				out[i].LastSeen = lastSeen
			}
			return nil
		}); err != nil {
		return nil, err
	}

	if err := s.eachRow(ctx,
		`SELECT dt.device_id, t.name FROM device_tag dt
			JOIN tag t ON t.id=dt.tag_id
			ORDER BY dt.device_id, t.name`,
		func(rows *sql.Rows) error {
			var devID int64
			var name string
			if err := rows.Scan(&devID, &name); err != nil {
				return err
			}
			if i, ok := byID[devID]; ok {
				out[i].TagNames = append(out[i].TagNames, name)
			}
			return nil
		}); err != nil {
		return nil, err
	}
	return out, nil
}

type SubnetIfaceIP struct {
	IfaceID  int64
	DeviceID int64
	IP       string
	MAC      *string
	Hostname *string
}

func (s *Store) ListSubnetIfaceIPs(ctx context.Context, subnetID int64) ([]SubnetIfaceIP, error) {
	rows, err := s.query(ctx, `SELECT f.id, f.device_id, a.ip, f.mac, f.hostname
		FROM ip_assignment a JOIN iface f ON f.id=a.iface_id
		WHERE a.subnet_id=?`, subnetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SubnetIfaceIP
	for rows.Next() {
		var r SubnetIfaceIP
		if err := rows.Scan(&r.IfaceID, &r.DeviceID, &r.IP, &r.MAC, &r.Hostname); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// IfaceOnline reports whether an iface is currently online along with its
// last-seen timestamp, for callers outside the store package (e.g. the
// device detail page).
func (s *Store) IfaceOnline(ctx context.Context, ifaceID int64) (bool, *string, error) {
	return s.ifaceOnline(ctx, ifaceID)
}

func (s *Store) ifaceOnline(ctx context.Context, ifaceID int64) (bool, *string, error) {
	var online bool
	var lastSeen *string
	err := s.queryRow(ctx, `SELECT online,last_seen FROM iface_status WHERE iface_id=?`, ifaceID).
		Scan(&online, &lastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil // never scanned: legitimately not online yet
	}
	if err != nil {
		// Anything else is a database problem, not an answer. Reporting it as
		// "offline" would make an unreachable database look identical to a
		// fleet that has genuinely gone down.
		return false, nil, err
	}
	return online, lastSeen, nil
}

// ListDeviceEvents returns the most recent events for a single device, same
// shape as ListEvents but filtered to deviceID.
func (s *Store) ListDeviceEvents(ctx context.Context, deviceID int64, limit int) ([]Event, error) {
	rows, err := s.query(ctx, `SELECT `+eventCols+` FROM event e LEFT JOIN device d ON d.id=e.device_id
		WHERE e.device_id=? ORDER BY e.id DESC LIMIT ?`, deviceID, limit)
	if err != nil {
		return nil, err
	}
	return scanEvents(rows)
}

// ListChildren returns devices whose parent_device_id is deviceID.
func (s *Store) ListChildren(ctx context.Context, deviceID int64) ([]Device, error) {
	rows, err := s.query(ctx, `SELECT `+deviceCols+` FROM device WHERE parent_device_id=? ORDER BY name`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeviceTags returns the full Tag rows attached to a device (compare
// deviceTagNames, which only returns names for the filterable list view).
func (s *Store) DeviceTags(ctx context.Context, deviceID int64) ([]Tag, error) {
	rows, err := s.query(ctx, `SELECT t.id,t.name,t.color FROM tag t
		JOIN device_tag dt ON dt.tag_id=t.id WHERE dt.device_id=? ORDER BY t.name`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tag
	for rows.Next() {
		var t Tag
		if err := rows.Scan(&t.ID, &t.Name, &t.Color); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) deviceTagNames(ctx context.Context, deviceID int64) ([]string, error) {
	rows, err := s.query(ctx, `SELECT t.name FROM tag t
		JOIN device_tag dt ON dt.tag_id=t.id WHERE dt.device_id=? ORDER BY t.name`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// CreateDiscoveredDevice creates a device, its interface and that interface's
// first IP assignment as one unit, returning both new ids.
//
// The scan engine used to do this as three separate writes. A failure after the
// device insert left a device row with no interface: it appeared in the device
// list with no IP or MAC, and because interfaces are matched by MAC, nothing
// would ever attach to it or recreate it. A partial write like that went from
// nearly impossible against a local file to merely unlikely against a database
// on the network.
//
// Marking the interface seen is deliberately left outside: it is an
// observation, and losing one is harmless, whereas a half-created device is
// not.
func (s *Store) CreateDiscoveredDevice(ctx context.Context, d Device, mac, hostname *string,
	subnetID int64, ip, kind string) (deviceID, ifaceID int64, err error) {
	err = s.withTx(ctx, func(c conn) error {
		devID, err := s.insertDeviceOn(ctx, c, d)
		if err != nil {
			return err
		}
		ifID, err := s.insertReturningIDOn(ctx, c,
			`INSERT INTO iface (device_id,mac,hostname) VALUES (?,?,?)`, devID, mac, hostname)
		if err != nil {
			return err
		}
		if _, err := s.insertReturningIDOn(ctx, c,
			`INSERT INTO ip_assignment (iface_id,subnet_id,ip,kind) VALUES (?,?,?,?)`,
			ifID, subnetID, ip, kind); err != nil {
			return err
		}
		deviceID, ifaceID = devID, ifID
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return deviceID, ifaceID, nil
}

// insertDeviceOn inserts d on an explicit connection, for the functions that
// create a device together with its interface in one transaction.
func (s *Store) insertDeviceOn(ctx context.Context, c conn, d Device) (int64, error) {
	// Scan-discovered devices start unreviewed, matching CreateDevice.
	reviewed := d.Source != "scan"
	return s.insertReturningIDOn(ctx, c,
		`INSERT INTO device (name,kind,notes,vendor,source,parent_device_id,proxmox_vmid,wg_pubkey,icon,reviewed,model,function)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.Name, d.Kind, d.Notes, d.Vendor, d.Source, d.ParentDeviceID, d.ProxmoxVMID,
		d.WGPubKey, d.Icon, reviewed, d.Model, d.Function)
}

// CreateDeviceWithIface creates a device and, when a MAC or an IP is given,
// its interface and that IP's assignment, all in one transaction. It backs the
// manual create form: a duplicate MAC or a bad parent id fails the whole
// create (see IsUniqueViolation, IsForeignKeyViolation) rather than leaving a
// device without the interface the user asked for.
func (s *Store) CreateDeviceWithIface(ctx context.Context, d Device, mac *string,
	subnetID int64, ip, kind string) (int64, error) {
	var deviceID int64
	err := s.withTx(ctx, func(c conn) error {
		devID, err := s.insertDeviceOn(ctx, c, d)
		if err != nil {
			return err
		}
		deviceID = devID
		if mac == nil && ip == "" {
			return nil
		}
		ifID, err := s.insertReturningIDOn(ctx, c,
			`INSERT INTO iface (device_id,mac,hostname) VALUES (?,?,?)`, devID, mac, nil)
		if err != nil {
			return err
		}
		if ip == "" {
			return nil
		}
		_, err = s.insertReturningIDOn(ctx, c,
			`INSERT INTO ip_assignment (iface_id,subnet_id,ip,kind) VALUES (?,?,?,?)`,
			ifID, subnetID, ip, kind)
		return err
	})
	if err != nil {
		return 0, err
	}
	return deviceID, nil
}

// DeviceNames returns the names of the devices among ids that still exist,
// keyed by id. Missing ids are simply absent.
func (s *Store) DeviceNames(ctx context.Context, ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.query(ctx, `SELECT id,name FROM device WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}
