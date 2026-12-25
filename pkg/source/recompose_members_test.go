package source

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/illiakochedykov/sff/pkg/mdapi"
	"github.com/illiakochedykov/sff/pkg/project"
)

// writeProject lays out a minimal sfdx project (default package "force-app")
// populated with the given source files (paths under main/default) and returns it.
func writeProject(t *testing.T, files map[string]string) *project.Project {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "sfdx-project.json"),
		[]byte(`{"packageDirectories":[{"path":"force-app","default":true}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, "force-app", "main", "default")
	for rel, content := range files {
		p := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	proj, err := project.Find(root)
	if err != nil {
		t.Fatal(err)
	}
	return proj
}

// TestRecomposeMembers resolves -m/-x members against a project (no catalog, so
// the fallbacks classify), exercising flat, decomposed, bundle, and static types
// plus a not-found warning.
func TestRecomposeMembers(t *testing.T) {
	proj := writeProject(t, map[string]string{
		"classes/Foo.cls":                                 "public class Foo {}",
		"classes/Foo.cls-meta.xml":                        metaXML("ApexClass"),
		"classes/Bar.cls":                                 "public class Bar {}",
		"classes/Bar.cls-meta.xml":                        metaXML("ApexClass"),
		"objects/Broker__c/Broker__c.object-meta.xml":     "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<CustomObject xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n    <label>Broker</label>\n</CustomObject>\n",
		"objects/Broker__c/fields/Name__c.field-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<CustomField xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n    <fullName>Name__c</fullName>\n    <type>Text</type>\n    <length>80</length>\n</CustomField>\n",
		"lwc/myCmp/myCmp.js":                              "export default class {}",
		"lwc/myCmp/myCmp.js-meta.xml":                     metaXML("LightningComponentBundle"),
		"staticresources/Logo.png":                        "PNGDATA",
		"staticresources/Logo.resource-meta.xml":          "<?xml version=\"1.0\"?>\n<StaticResource xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n<contentType>image/png</contentType>\n</StaticResource>\n",
	})

	pkg := &mdapi.Package{Types: []mdapi.PackageTypes{
		{Name: "ApexClass", Members: []string{"Foo"}},
		{Name: "CustomObject", Members: []string{"Broker__c"}},
		{Name: "LightningComponentBundle", Members: []string{"myCmp"}},
		{Name: "StaticResource", Members: []string{"Logo"}},
		{Name: "ApexClass", Members: []string{"Ghost"}}, // not in project
	}}

	rec, err := RecomposeMembers(proj, pkg, "60.0", nil)
	if err != nil {
		t.Fatalf("RecomposeMembers: %v", err)
	}

	// Only the requested ApexClass (Foo) is pulled in, not its sibling Bar.
	mustHave(t, rec, "classes/Foo.cls", "classes/Foo.cls-meta.xml")
	if _, ok := rec.Entries["classes/Bar.cls"]; ok {
		t.Error("Bar.cls leaked in: -m should select only the named member")
	}

	// Decomposed object is folded; bundle and static resource resolve too.
	if obj, ok := rec.Entries["objects/Broker__c.object"]; !ok {
		t.Error("missing recomposed object")
	} else if !bytes.Contains(obj, []byte("<fullName>Name__c</fullName>")) {
		t.Errorf("object did not fold field:\n%s", obj)
	}
	mustHave(t, rec, "lwc/myCmp/myCmp.js", "staticresources/Logo.resource", "staticresources/Logo.resource-meta.xml")

	// The missing member is a warning, not a failure.
	if !hasWarning(rec.Warnings, "ApexClass:Ghost") {
		t.Errorf("expected a not-found warning for Ghost, got %v", rec.Warnings)
	}
}

// TestRecomposeMembersWildcard selects every member of a type with "*".
func TestRecomposeMembersWildcard(t *testing.T) {
	proj := writeProject(t, map[string]string{
		"classes/Foo.cls":          "public class Foo {}",
		"classes/Foo.cls-meta.xml": metaXML("ApexClass"),
		"classes/Bar.cls":          "public class Bar {}",
		"classes/Bar.cls-meta.xml": metaXML("ApexClass"),
	})
	pkg := &mdapi.Package{Types: []mdapi.PackageTypes{{Name: "ApexClass", Members: []string{"*"}}}}

	rec, err := RecomposeMembers(proj, pkg, "60.0", nil)
	if err != nil {
		t.Fatalf("RecomposeMembers: %v", err)
	}
	mustHave(t, rec, "classes/Foo.cls", "classes/Bar.cls")
	var members []string
	for _, ty := range rec.Package.Types {
		if ty.Name == "ApexClass" {
			members = ty.Members
		}
	}
	if !equalStrings(members, []string{"Bar", "Foo"}) {
		t.Errorf("wildcard ApexClass members = %v, want [Bar Foo]", members)
	}
}

// TestRecomposeMembersCustomLabel selects individual custom labels out of the
// single shared CustomLabels.labels-meta.xml file via the Metadata API's
// "CustomLabel" child type, leaving unselected labels out of the deploy.
func TestRecomposeMembersCustomLabel(t *testing.T) {
	proj := writeProject(t, map[string]string{
		"labels/CustomLabels.labels-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomLabels xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n" +
			"    <labels>\n" +
			"        <fullName>Greeting</fullName>\n" +
			"        <value>Hello</value>\n" +
			"    </labels>\n" +
			"    <labels>\n" +
			"        <fullName>Farewell</fullName>\n" +
			"        <value>Bye</value>\n" +
			"    </labels>\n" +
			"</CustomLabels>\n",
	})
	pkg := &mdapi.Package{Types: []mdapi.PackageTypes{
		{Name: "CustomLabel", Members: []string{"Greeting", "Ghost"}},
	}}

	rec, err := RecomposeMembers(proj, pkg, "60.0", nil)
	if err != nil {
		t.Fatalf("RecomposeMembers: %v", err)
	}

	data, ok := rec.Entries["labels/CustomLabels.labels"]
	if !ok {
		t.Fatal("missing labels/CustomLabels.labels entry")
	}
	if !bytes.Contains(data, []byte("<fullName>Greeting</fullName>")) {
		t.Errorf("Greeting missing from recomposed labels:\n%s", data)
	}
	if bytes.Contains(data, []byte("<fullName>Farewell</fullName>")) {
		t.Errorf("Farewell leaked in: -m should select only the named label\n%s", data)
	}

	if !hasWarning(rec.Warnings, "CustomLabel:Ghost") {
		t.Errorf("expected a not-found warning for Ghost, got %v", rec.Warnings)
	}

	var members []string
	for _, ty := range rec.Package.Types {
		if ty.Name == "CustomLabel" {
			members = ty.Members
		}
	}
	if !equalStrings(members, []string{"Greeting"}) {
		t.Errorf("CustomLabel members = %v, want [Greeting]", members)
	}
}

// TestRecomposeMembersCustomLabelWildcard selects every label with "*", which
// should ingest the shared file whole rather than going through per-label
// extraction.
func TestRecomposeMembersCustomLabelWildcard(t *testing.T) {
	proj := writeProject(t, map[string]string{
		"labels/CustomLabels.labels-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomLabels xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n" +
			"    <labels>\n" +
			"        <fullName>Greeting</fullName>\n" +
			"        <value>Hello</value>\n" +
			"    </labels>\n" +
			"</CustomLabels>\n",
	})
	pkg := &mdapi.Package{Types: []mdapi.PackageTypes{
		{Name: "CustomLabel", Members: []string{"*"}},
	}}

	rec, err := RecomposeMembers(proj, pkg, "60.0", nil)
	if err != nil {
		t.Fatalf("RecomposeMembers: %v", err)
	}
	mustHave(t, rec, "labels/CustomLabels.labels")
	if len(rec.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", rec.Warnings)
	}
}

// TestRecomposeMembersCustomField selects a decomposed CustomObject child
// (CustomField) directly. The Metadata API rejects a lone field file, so the
// zip must carry the composed parent object, but only with the requested
// field (other children would be "Not in package.xml"), and the manifest stays
// narrowed to just that field.
func TestRecomposeMembersCustomField(t *testing.T) {
	proj := writeProject(t, map[string]string{
		"objects/Account/Account.object-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomObject xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n    <label>Account</label>\n</CustomObject>\n",
		"objects/Account/fields/Name__c.field-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomField xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n" +
			"    <fullName>Name__c</fullName>\n" +
			"    <type>Text</type>\n" +
			"    <length>80</length>\n" +
			"</CustomField>\n",
		"objects/Account/fields/Other__c.field-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomField xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n" +
			"    <fullName>Other__c</fullName>\n" +
			"    <type>Text</type>\n" +
			"    <length>10</length>\n" +
			"</CustomField>\n",
		"objects/Contact/Contact.object-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomObject xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n    <label>Contact</label>\n</CustomObject>\n",
	})
	pkg := &mdapi.Package{Types: []mdapi.PackageTypes{
		{Name: "CustomField", Members: []string{"Account.Name__c", "Account.Ghost__c"}},
	}}

	rec, err := RecomposeMembers(proj, pkg, "60.0", nil)
	if err != nil {
		t.Fatalf("RecomposeMembers: %v", err)
	}

	obj, ok := rec.Entries["objects/Account.object"]
	if !ok {
		t.Fatalf("missing objects/Account.object entry (the composed parent), got %v", entryPaths(rec))
	}
	// The object is composed with just the requested field.
	if !bytes.Contains(obj, []byte("<fullName>Name__c</fullName>")) {
		t.Errorf("composed object missing the requested field:\n%s", obj)
	}
	if bytes.Contains(obj, []byte("<fullName>Other__c</fullName>")) {
		t.Errorf("composed object contains a field that wasn't requested:\n%s", obj)
	}
	if _, leaked := rec.Entries["objects/Contact.object"]; leaked {
		t.Error("Contact leaked in: -m should only pull the requested field's parent object")
	}
	if !hasWarning(rec.Warnings, "CustomField:Account.Ghost__c") {
		t.Errorf("expected a not-found warning for Ghost__c, got %v", rec.Warnings)
	}

	// The manifest stays narrow: just the requested field, not the whole object.
	var customFieldMembers, customObjectMembers []string
	for _, ty := range rec.Package.Types {
		switch ty.Name {
		case "CustomField":
			customFieldMembers = ty.Members
		case "CustomObject":
			customObjectMembers = ty.Members
		}
	}
	if !equalStrings(customFieldMembers, []string{"Account.Name__c"}) {
		t.Errorf("CustomField members = %v, want [Account.Name__c]", customFieldMembers)
	}
	if len(customObjectMembers) != 0 {
		t.Errorf("unexpected CustomObject members = %v, want none", customObjectMembers)
	}
}

// TestRecomposeMembersCustomFieldWildcard selects every CustomField across
// every object with "*", still narrowing the manifest per field.
func TestRecomposeMembersCustomFieldWildcard(t *testing.T) {
	proj := writeProject(t, map[string]string{
		"objects/Account/fields/Name__c.field-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomField xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n" +
			"    <fullName>Name__c</fullName>\n" +
			"    <type>Text</type>\n" +
			"</CustomField>\n",
		"objects/Contact/fields/Other__c.field-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomField xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n" +
			"    <fullName>Other__c</fullName>\n" +
			"    <type>Text</type>\n" +
			"</CustomField>\n",
	})
	pkg := &mdapi.Package{Types: []mdapi.PackageTypes{{Name: "CustomField", Members: []string{"*"}}}}

	rec, err := RecomposeMembers(proj, pkg, "60.0", nil)
	if err != nil {
		t.Fatalf("RecomposeMembers: %v", err)
	}
	mustHave(t, rec, "objects/Account.object", "objects/Contact.object")

	var members []string
	for _, ty := range rec.Package.Types {
		if ty.Name == "CustomField" {
			members = ty.Members
		}
	}
	if !equalStrings(members, []string{"Account.Name__c", "Contact.Other__c"}) {
		t.Errorf("wildcard CustomField members = %v, want [Account.Name__c Contact.Other__c]", members)
	}
}

// TestRecomposeMembersCustomFieldThenWholeObject selects a field narrowly and
// also the whole parent CustomObject in the same deploy; the whole-object
// selection must win, registering just "CustomObject:Account" rather than
// also listing the narrower field member.
func TestRecomposeMembersCustomFieldThenWholeObject(t *testing.T) {
	proj := writeProject(t, map[string]string{
		"objects/Account/Account.object-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomObject xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n    <label>Account</label>\n</CustomObject>\n",
		"objects/Account/fields/Name__c.field-meta.xml": "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<CustomField xmlns=\"http://soap.sforce.com/2006/04/metadata\">\n" +
			"    <fullName>Name__c</fullName>\n" +
			"    <type>Text</type>\n" +
			"</CustomField>\n",
	})
	pkg := &mdapi.Package{Types: []mdapi.PackageTypes{
		{Name: "CustomField", Members: []string{"Account.Name__c"}},
		{Name: "CustomObject", Members: []string{"Account"}},
	}}

	rec, err := RecomposeMembers(proj, pkg, "60.0", nil)
	if err != nil {
		t.Fatalf("RecomposeMembers: %v", err)
	}
	mustHave(t, rec, "objects/Account.object")

	var customFieldMembers, customObjectMembers []string
	for _, ty := range rec.Package.Types {
		switch ty.Name {
		case "CustomField":
			customFieldMembers = ty.Members
		case "CustomObject":
			customObjectMembers = ty.Members
		}
	}
	if len(customFieldMembers) != 0 {
		t.Errorf("unexpected CustomField members = %v, want none (whole object should win)", customFieldMembers)
	}
	if !equalStrings(customObjectMembers, []string{"Account"}) {
		t.Errorf("CustomObject members = %v, want [Account]", customObjectMembers)
	}
}

func entryPaths(rec *RecomposeResult) []string {
	paths := make([]string, 0, len(rec.Entries))
	for p := range rec.Entries {
		paths = append(paths, p)
	}
	return paths
}

func hasWarning(warnings []string, sub string) bool {
	for _, w := range warnings {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}
