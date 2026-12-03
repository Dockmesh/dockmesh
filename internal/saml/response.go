package saml

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/beevik/etree"
	crewjam "github.com/crewjam/saml"
	"github.com/crewjam/saml/xmlenc"
)

const (
	assertionNS = "urn:oasis:names:tc:SAML:2.0:assertion"
	protocolNS  = "urn:oasis:names:tc:SAML:2.0:protocol"
	soapNS      = "http://schemas.xmlsoap.org/soap/envelope/"
	xmlencNS    = "http://www.w3.org/2001/04/xmlenc#"
)

// maxArtifactResponse bounds an artifact resolution answer; a larger one
// is refused.
const maxArtifactResponse = 1 << 20

// maxACSBody bounds the posted form; signed and encrypted responses stay
// far below it, and each EncryptedAssertion in it costs an RSA decryption.
const maxACSBody = 1 << 20

// Limits on what is parsed before a signature is checked. SAML elements have
// a handful of attributes and responses hardly any comments; crewjam's XML
// check and goxmldsig's canonicalization take quadratic time in them.
const (
	maxComments    = 64
	maxAttributes  = 128
	maxDepth       = 64 // crewjam's own limit
	maxDecryptions = 16
)

// errEncrypted marks a failure behind a decryption.
var errEncrypted = errors.New("response has encrypted assertions")

var errForeignElement = errors.New("assertion element outside the SAML assertion namespace")

// parseResponse validates the IdP's answer with crewjam. The panic recovery
// and the namespace check are a second layer.
func parseResponse(sp *crewjam.ServiceProvider, r *http.Request, requestIDs []string) (*crewjam.Assertion, error) {
	var raw []byte
	var artifact *capturedBody
	if r.Form.Get("SAMLart") != "" {
		artifact = &capturedBody{}
		sp.HTTPClient = capturingClient(sp.HTTPClient, artifact)
	} else {
		var err error
		if raw, err = base64.StdEncoding.DecodeString(r.PostForm.Get("SAMLResponse")); err != nil {
			return nil, fmt.Errorf("%w: response is not base64", ErrInvalidAssertion)
		}
	}
	if artifact == nil {
		select {
		case parseSlots <- struct{}{}:
			defer func() { <-parseSlots }()
		case <-time.After(parseWait):
			return nil, ErrBusy
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	encrypted, err := checkCost(raw, sp, artifact != nil)
	if err != nil {
		return nil, err
	}
	a, err := parseRecovering(sp, r, requestIDs)
	if errors.Is(err, ErrLoginFailed) {
		return nil, err
	}
	if err != nil && encrypted {
		// Whether a spliced CBC ciphertext parsed must not show in the code.
		return nil, fmt.Errorf("%w: %w: %w", ErrInvalidAssertion, errEncrypted, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidAssertion, err)
	}
	if artifact != nil {
		if artifact.tooLarge {
			return nil, fmt.Errorf("%w: artifact response too large", ErrInvalidAssertion)
		}
		raw = artifact.buf.Bytes()
	}
	if err := checkNamespaces(raw, sp); errors.Is(err, ErrLoginFailed) {
		return nil, err
	} else if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidAssertion, err)
	}
	return a, nil
}

// checkCost refuses a response that would be expensive to parse, also when
// the expensive part is encrypted to sp. Anyone can send one: no signature
// was checked yet. It reports whether the response has encrypted assertions.
// An artifact answer comes from the IdP and is not checked.
func checkCost(raw []byte, sp *crewjam.ServiceProvider, artifact bool) (encrypted bool, err error) {
	defer func() {
		if v := recover(); v != nil {
			slog.Error("saml: response check panicked", "panic", fmt.Sprint(v))
			err = ErrLoginFailed
		}
	}()
	if artifact {
		return false, nil
	}
	if err := checkTokens(raw); err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidAssertion, err)
	}
	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(raw); err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidAssertion, err)
	}
	if doc.Root() == nil {
		return false, fmt.Errorf("%w: no root element", ErrInvalidAssertion)
	}
	tries := maxDecryptions
	for _, el := range doc.Root().ChildElements() {
		if el.Tag != "EncryptedAssertion" {
			continue
		}
		encrypted = true
		plains, err := decryptAssertion(el, sp, &tries)
		if err != nil {
			return true, fmt.Errorf("%w: %w", ErrInvalidAssertion, err)
		}
		for _, plain := range plains {
			if err := checkTokens(plain); err != nil {
				return true, fmt.Errorf("%w: %w", ErrInvalidAssertion, err)
			}
		}
	}
	return encrypted, nil
}

func checkTokens(raw []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(raw)) //nolint:gosec // G709: only tokens are read, nothing is unmarshalled
	// Like crewjam: some IdPs declare utf-16 on text that is UTF-8.
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	depth, comments := 0, 0
	for {
		tok, err := dec.RawToken()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("invalid xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth++; depth > maxDepth {
				return fmt.Errorf("elements nested more than %d deep", maxDepth)
			}
			if len(t.Attr) > maxAttributes {
				return fmt.Errorf("element with more than %d attributes", maxAttributes)
			}
		case xml.EndElement:
			depth--
		case xml.Comment, xml.ProcInst, xml.Directive:
			if comments++; comments > maxComments {
				return fmt.Errorf("more than %d comments or instructions", maxComments)
			}
		}
	}
}

// parseSlots keeps posted responses, which anyone can send, from taking every
// core.
var parseSlots = make(chan struct{}, 2)

const parseWait = 10 * time.Second

func parseRecovering(sp *crewjam.ServiceProvider, r *http.Request, requestIDs []string) (a *crewjam.Assertion, err error) {
	defer func() {
		if v := recover(); v != nil {
			slog.Error("saml: response parser panicked", "panic", fmt.Sprint(v))
			a, err = nil, ErrLoginFailed
		}
	}()
	return sp.ParseResponse(r, requestIDs)
}

// checkedChildren lists, per assertion element, the children that must be
// in the assertion namespace; the identity and the roles come from them.
var checkedChildren = map[string][]string{
	"Assertion":          {"Subject", "Issuer", "Conditions", "AttributeStatement", "AuthnStatement"},
	"Subject":            {"NameID", "SubjectConfirmation"},
	"AttributeStatement": {"Attribute"},
	"Attribute":          {"AttributeValue"},
}

// checkNamespaces refuses a response in which one of those children is
// from another namespace, also inside assertions encrypted to sp.
// Assertions that don't decrypt are skipped: crewjam can't accept them either.
func checkNamespaces(raw []byte, sp *crewjam.ServiceProvider) (err error) {
	defer func() {
		if v := recover(); v != nil {
			slog.Error("saml: namespace check panicked", "panic", fmt.Sprint(v))
			err = ErrLoginFailed
		}
	}()
	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(raw); err != nil {
		return err
	}
	if len(doc.ChildElements()) != 1 {
		return errors.New("response must have exactly one root element")
	}
	return checkTree(doc.Root(), processedResponse(doc.Root()), sp)
}

// processedResponse is the Response whose direct EncryptedAssertions
// crewjam decrypts: the root, or the one inside an artifact answer.
func processedResponse(root *etree.Element) *etree.Element {
	if is(root, protocolNS, "Response") {
		return root
	}
	el := root
	for _, step := range []struct{ ns, tag string }{
		{soapNS, "Body"}, {protocolNS, "ArtifactResponse"}, {protocolNS, "Response"},
	} {
		var next *etree.Element
		for _, c := range el.ChildElements() {
			if is(c, step.ns, step.tag) {
				next = c
				break
			}
		}
		if next == nil {
			return nil
		}
		el = next
	}
	return el
}

func is(el *etree.Element, ns, tag string) bool {
	return el.Tag == tag && el.NamespaceURI() == ns
}

// checkTree refuses a document that binds one prefix to two namespaces, so
// that no re-serialisation of an assertion can resolve a prefix differently
// from the XML checked here, and one with a checkedChildren element from
// another namespace.
func checkTree(root, response *etree.Element, sp *crewjam.ServiceProvider) error {
	c := &treeCheck{response: response, sp: sp, bound: map[string]string{}}
	scope := namespaces{}.enter(root)
	if err := c.prefix(root, scope); err != nil {
		return err
	}
	return c.children(root, scope)
}

// namespaces maps the prefixes in scope to their namespace. Walking with it
// takes linear time; etree's NamespaceURI searches every ancestor each time.
type namespaces map[string]string

func (n namespaces) enter(el *etree.Element) namespaces {
	var next namespaces
	for _, a := range el.Attr {
		var prefix string
		switch {
		case a.Space == "xmlns":
			prefix = a.Key
		case a.Space != "" || a.Key != "xmlns":
			continue
		}
		if next == nil {
			next = maps.Clone(n)
		}
		next[prefix] = a.Value
	}
	if next == nil {
		return n
	}
	return next
}

type treeCheck struct {
	response *etree.Element
	sp       *crewjam.ServiceProvider
	bound    map[string]string
}

func (t *treeCheck) prefix(el *etree.Element, scope namespaces) error {
	if el.Space == "" {
		return nil
	}
	ns := scope[el.Space]
	if prev, ok := t.bound[el.Space]; ok && prev != ns {
		return fmt.Errorf("%w: prefix %q bound to two namespaces", errForeignElement, el.Space)
	}
	t.bound[el.Space] = ns
	return nil
}

func (t *treeCheck) children(el *etree.Element, scope namespaces) error {
	inAssertion := scope[el.Space] == assertionNS
	for _, c := range el.ChildElements() {
		inner := scope.enter(c)
		ns := inner[c.Space]
		if err := t.prefix(c, inner); err != nil {
			return err
		}
		if inAssertion && ns != assertionNS && slices.Contains(checkedChildren[el.Tag], c.Tag) {
			return fmt.Errorf("%w: %s in %s", errForeignElement, c.Tag, el.Tag)
		}
		if el == t.response && ns == assertionNS && c.Tag == "EncryptedAssertion" {
			if err := t.encrypted(c); err != nil {
				return err
			}
			continue
		}
		if err := t.children(c, inner); err != nil {
			return err
		}
	}
	return nil
}

func (t *treeCheck) encrypted(el *etree.Element) error {
	tries := maxDecryptions
	plains, err := decryptAssertion(el, t.sp, &tries)
	if err != nil {
		return err
	}
	for _, plain := range plains {
		doc := etree.NewDocument()
		if err := doc.ReadFromBytes(plain); err != nil || doc.Root() == nil {
			continue
		}
		if err := checkTree(doc.Root(), nil, t.sp); err != nil {
			return err
		}
	}
	return nil
}

// decryptAssertion returns what sp's key makes of an EncryptedAssertion, once
// per content key: crewjam picks one of them. Each EncryptedKey takes one off
// tries, which the assertions of a response share.
func decryptAssertion(el *etree.Element, sp *crewjam.ServiceProvider, tries *int) ([][]byte, error) {
	var data *etree.Element
	for _, c := range el.ChildElements() {
		if c.Tag != "EncryptedData" {
			continue
		}
		if data != nil {
			return nil, errors.New("more than one EncryptedData in an EncryptedAssertion")
		}
		data = c
	}
	if data == nil {
		return nil, nil
	}
	keys := append(el.FindElements("./EncryptedKey"), data.FindElements("./KeyInfo/EncryptedKey")...)
	if *tries -= len(keys); *tries < 0 {
		return nil, fmt.Errorf("more than %d encrypted keys", maxDecryptions)
	}
	bare := data.Copy()
	for _, k := range bare.FindElements("./KeyInfo/EncryptedKey") {
		k.Parent().RemoveChild(k)
	}
	var out [][]byte
	seen := map[string]bool{}
	for _, k := range keys {
		key, err := xmlenc.Decrypt(sp.Key, k)
		if err != nil || seen[string(key)] {
			continue
		}
		seen[string(key)] = true
		if plain, err := xmlenc.Decrypt(key, bare); err == nil {
			out = append(out, plain)
		}
	}
	return out, nil
}

// capturedBody keeps the artifact resolution answer crewjam reads, so the
// namespace check sees the same XML.
type capturedBody struct {
	buf      bytes.Buffer
	tooLarge bool
}

var errArtifactTooLarge = errors.New("artifact response too large")

// Write fails past the limit, so crewjam stops reading the answer too.
func (c *capturedBody) Write(p []byte) (int, error) {
	if c.tooLarge || c.buf.Len()+len(p) > maxArtifactResponse {
		c.tooLarge = true
		return 0, errArtifactTooLarge
	}
	return c.buf.Write(p)
}

func capturingClient(base *http.Client, into *capturedBody) *http.Client {
	if base == nil {
		base = &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	c := *base
	next := c.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// After a redirect only the answer crewjam goes on to read counts.
		into.buf.Reset()
		into.tooLarge = false
		resp, err := next.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, into), resp.Body}
		return resp, nil
	})
	return &c
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
