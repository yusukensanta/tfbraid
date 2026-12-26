package main

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"time"
)

// material is what some types need and what should not be in a repository: a
// key with its certificate, and a password, which a scan for secrets could not
// tell from a real one. It is made for each run.
type material struct {
	certificate, privateKey string // PEM
	publicKey               string // as OpenSSH writes it
	password                string // for databases, brokers, and secrets
	zip                     string // an archive with the code of a function, base64
}

func makeMaterial() (material, error) {
	var m material
	// Letters of both cases and digits, as Redshift asks for.
	m.password = "aA1" + rand.Text()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return m, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "predicted.example.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return m, err
	}
	m.certificate = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	m.privateKey = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	// RFC 4253, 6.6: the name of the algorithm, the exponent, the modulus,
	// each behind its length. The first bit of a number is its sign.
	var wire []byte
	for _, part := range [][]byte{[]byte("ssh-rsa"), big.NewInt(int64(key.E)).Bytes(), append([]byte{0}, key.N.Bytes()...)} {
		wire = append(binary.BigEndian.AppendUint32(wire, uint32(len(part))), part...)
	}
	m.publicKey = "ssh-rsa " + base64.StdEncoding.EncodeToString(wire)

	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	f, err := z.Create("index.py")
	if err != nil {
		return m, err
	}
	if _, err := f.Write([]byte("def handler(event, context): return None\n")); err != nil {
		return m, err
	}
	if err := z.Close(); err != nil {
		return m, err
	}
	m.zip = base64.StdEncoding.EncodeToString(archive.Bytes())
	return m, nil
}
