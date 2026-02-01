package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	ErrInvalidOpCode   = errors.New("invalid opcode")
	ErrInvalidFilename = errors.New("invalid filename")
	ErrInvalidMode     = errors.New("invalid or unsupported mode")
	ErrNoFilenameTerm  = errors.New("missing filename null terminator")
	ErrNoModeTerm      = errors.New("missing mode null terminator")
)

const (
	MaxFilenameLength = 255
	MaxModeLength     = 20
	MinDataLength     = 2
	MaxDataLength     = 255

	OpRRQ   = 1
	OpWRQ   = 2
	OpData  = 3
	OpAck   = 4
	OpError = 5
)

type TFTPErrorCode uint16

const (
	ErrNotDefined TFTPErrorCode = iota
	ErrFileNotFound
	ErrAccessViolation
	ErrDiskFull
	ErrIllegalOp
	ErrUnknownTID
	ErrFileExists
	ErrNoSuchUser
)

var tftpErrorMessages = map[TFTPErrorCode]string{
	ErrNotDefined:      "not defined",
	ErrFileNotFound:    "file not found",
	ErrAccessViolation: "access violation",
	ErrDiskFull:        "disk full or allocation exceeded",
	ErrIllegalOp:       "illegal TFTP operation",
	ErrUnknownTID:      "uknown transfer ID",
	ErrFileExists:      "file already exists",
	ErrNoSuchUser:      "no such user",
}

func (e TFTPErrorCode) String() string {
	if msg, ok := tftpErrorMessages[e]; ok {
		return msg
	}

	return "unknown error"
}

type ErrorPacket struct {
	ErrorCode TFTPErrorCode
	ErrMsg    string
}

func NewErrorPacket(code TFTPErrorCode) *ErrorPacket {
	return &ErrorPacket{
		ErrorCode: code,
		ErrMsg:    code.String(),
	}
}

func (ep *ErrorPacket) Marshal() []byte {
	cap := 2 + 2 + len(ep.ErrMsg) + 1
	data := make([]byte, 0, cap)

	data = binary.BigEndian.AppendUint16(data, OpError)
	data = binary.BigEndian.AppendUint16(data, uint16(ep.ErrorCode))
	data = append(data, ep.ErrMsg...)
	data = binary.BigEndian.AppendUint16(data, 0)

	return data
}

type RequestPacket struct {
	Opcode   uint16
	Filename string
	Mode     string
}

func (rp *RequestPacket) Marshal() ([]byte, error) {
	if rp.Filename == "" {
		return nil, ErrInvalidFilename
	}

	if rp.Mode == "" {
		return nil, ErrInvalidMode
	}

	cap := 2 + len(rp.Filename) + 1 + len(rp.Mode) + 1

	data := make([]byte, 0, cap)
	data = binary.BigEndian.AppendUint16(data, rp.Opcode)
	data = append(data, rp.Filename...)
	data = binary.BigEndian.AppendUint16(data, 0)
	data = append(data, strings.ToLower(rp.Mode)...)
	data = binary.BigEndian.AppendUint16(data, 0)

	return data, nil
}

func (rp *RequestPacket) Unmarshal(data []byte) error {
	if len(data) < MinDataLength || len(data) > MaxDataLength {
		return ErrInvalidFilename
	}

	opcode := binary.BigEndian.Uint16(data[:2])
	if opcode != OpRRQ && opcode != OpWRQ {
		return ErrInvalidOpCode
	}
	rp.Opcode = opcode

	filenameBytes, remainder, foundFilename := bytes.Cut(data[2:], []byte{0})
	if !foundFilename {
		return ErrNoFilenameTerm
	}

	// TODO: maybe check if filename has '/'?
	if len(filenameBytes) == 0 || len(filenameBytes) > MaxFilenameLength {
		return ErrInvalidFilename
	}
	rp.Filename = string(filenameBytes)

	modeBytes, _, foundMode := bytes.Cut(remainder, []byte{0})
	if !foundMode {
		return ErrNoModeTerm
	}

	modStr := string(bytes.ToLower(modeBytes))

	if modStr != "octet" {
		return ErrInvalidMode
	}
	rp.Mode = modStr

	return nil
}

type DataPacket struct {
	BlockNum uint16
	Data     []byte
}

func NewDataPacket(blockNum uint16, payload []byte) *DataPacket {
	return &DataPacket{
		BlockNum: blockNum,
		Data:     payload,
	}
}

func (dp *DataPacket) Marshal() []byte {
	cap := 2 + 2 + len(dp.Data)

	data := make([]byte, 0, cap)
	data = binary.BigEndian.AppendUint16(data, OpData)
	data = binary.BigEndian.AppendUint16(data, dp.BlockNum)
	data = append(data, dp.Data...)

	return data
}

type AckPacket struct {
	BlockNum uint16
}

func NewAckPacket(blockNum uint16) *AckPacket {
	return &AckPacket{
		BlockNum: blockNum,
	}
}

func (ap *AckPacket) Marshal() []byte {
	cap := 2 + 2

	data := make([]byte, 0, cap)
	data = binary.BigEndian.AppendUint16(data, OpAck)
	data = binary.BigEndian.AppendUint16(data, ap.BlockNum)

	return data
}

func sendError(code TFTPErrorCode, conn *net.UDPConn, addr *net.UDPAddr) {
	errorPacket := NewErrorPacket(code)
	data := errorPacket.Marshal()
	_, err := conn.WriteToUDP(data, addr)
	if err != nil {
		log.Printf("failed to send error packet %v: ", err)
	}
}

func handleReadRequest(addr *net.UDPAddr, filename string) {
	localAddr := &net.UDPAddr{IP: net.IPv4zero, Port: 0}

	conn, err := net.ListenUDP("udp", localAddr)
	if err != nil {
		// TODO: figure out what i want to do with this error.
		panic(err)
	}
	defer conn.Close()

	file, err := os.Open(filename)
	if err != nil {
		// TODO: maybe ErrAccessViolation since at this point we should know that the file exists because filename is valid
		sendError(ErrFileNotFound, conn, addr)
		return
	}
	defer file.Close()

	var blockNum uint16 = 1

	for {
		buf := make([]byte, 512)
		offset := int64(blockNum-1) * 512

		n, err := file.ReadAt(buf, offset)
		if err != nil && err != io.EOF {
			// TODO: properly handle error
			panic(err)
		}

		dataPacket := NewDataPacket(blockNum, buf[:n])
		conn.WriteToUDP(dataPacket.Marshal(), addr)

		ackBuf := make([]byte, 4)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, remoteAddr, err := conn.ReadFromUDP(ackBuf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			return
		}

		if remoteAddr.String() != addr.String() {
			sendError(ErrUnknownTID, conn, remoteAddr)
			continue
		}

		opCode := binary.BigEndian.Uint16(ackBuf[:2])
		recvBlock := binary.BigEndian.Uint16(ackBuf[2:4])

		if opCode == OpAck && recvBlock == blockNum {
			if len(dataPacket.Data) < 512 {
				return
			}
			blockNum++
		} else {
			sendError(ErrIllegalOp, conn, addr)
			return
		}
	}
}

func handleWriteRequest(addr *net.UDPAddr, filename string) {
	localAddr := &net.UDPAddr{IP: net.IPv4zero, Port: 0}

	conn, err := net.ListenUDP("udp", localAddr)
	if err != nil {
		// TODO: still don't know wtf i should do with these errors
		panic(err)
	}
	defer conn.Close()

	ext := filepath.Ext(filename)
	base := filename[:len(filename)-len(ext)]
	pattern := base + ".*" + ext

	tempFile, err := os.CreateTemp("./", pattern)
	if err != nil {
		// TODO: ugggh panic i guess
		panic(err)
	}
	defer os.Remove(tempFile.Name())
	defer tempFile.Close()

	var blockNum uint16

	for {
		ackPacket := NewAckPacket(blockNum)
		conn.WriteToUDP(ackPacket.Marshal(), addr)

		dataBuf := make([]byte, 516)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, remoteAddr, err := conn.ReadFromUDP(dataBuf)

		if err != nil {
			// TODO: ...
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			return
		}

		if remoteAddr.String() != addr.String() {
			sendError(ErrUnknownTID, conn, remoteAddr)
			continue
		}

		opCode := binary.BigEndian.Uint16(dataBuf[:2])
		recvBlock := binary.BigEndian.Uint16(dataBuf[2:4])

		if opCode == OpData {

			if recvBlock == blockNum+1 {
				data := dataBuf[:n]

				_, err = tempFile.Write(data[4:])
				if err != nil {
					// TODO: something went wrong with writing to file
					panic(err)
				}

				blockNum++

				if len(data) < 512 {
					ackPacket := NewAckPacket(blockNum)
					conn.WriteToUDP(ackPacket.Marshal(), addr)

					tempFile.Close()
					err := os.Rename(tempFile.Name(), filename)
					if err != nil {
						// TODO: handle this
						panic(err)
					}

					log.Printf("file %s uploaded successfully...", filename)
					return
				}
			} else {
				ackPacket := NewAckPacket(recvBlock)
				conn.WriteToUDP(ackPacket.Marshal(), addr)
			}

		} else {
			sendError(ErrIllegalOp, conn, addr)
			return
		}

	}
}

func main() {
	addr, err := net.ResolveUDPAddr("udp", ":69")
	if err != nil {
		// TODO: think about how I want to properly handle this error
		panic(err)
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		// TODO: think about how I want to properly handle this error
		panic(err)
	}
	defer conn.Close()

	log.Println("UDP server listening on: ", addr)

	for {
		buf := make([]byte, 1024)

		n, remoteAddr, err := conn.ReadFromUDP(buf)
		if err != nil {
			continue
		}

		log.Printf("received %d bytes from %s: %s\n", n, remoteAddr, string(buf[:n]))

		requestPacket := &RequestPacket{}
		err = requestPacket.Unmarshal(buf[:n])
		if err != nil {
			var code TFTPErrorCode = ErrNotDefined

			if errors.Is(err, ErrInvalidOpCode) {
				code = ErrIllegalOp
			}

			if errors.Is(err, ErrInvalidFilename) || errors.Is(err, ErrNoFilenameTerm) {
				code = ErrAccessViolation
			}

			sendError(code, conn, remoteAddr)
			continue
		}

		if requestPacket.Opcode == OpRRQ {
			code, hasError := canRead(requestPacket.Filename)
			if hasError {
				sendError(code, conn, remoteAddr)
				continue
			}

			go handleReadRequest(remoteAddr, requestPacket.Filename)
		} else {
			code, hasError := canWrite(requestPacket.Filename)
			if hasError {
				sendError(code, conn, remoteAddr)
				continue
			}

			go handleWriteRequest(remoteAddr, requestPacket.Filename)
		}

	}
}

func canRead(filename string) (TFTPErrorCode, bool) {
	file, err := os.OpenFile(filename, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrFileNotFound, true
		}

		if errors.Is(err, os.ErrPermission) {
			return ErrAccessViolation, true
		}

		return ErrNotDefined, true

	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrFileNotFound, true
		}

		if errors.Is(err, os.ErrPermission) {
			return ErrAccessViolation, true
		}

		return ErrNotDefined, true
	}

	if info.IsDir() {
		return ErrAccessViolation, true
	}

	return 0, false
}

func canWrite(filename string) (TFTPErrorCode, bool) {
	file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return ErrAccessViolation, true
		}

		if errors.Is(err, os.ErrExist) {
			return ErrFileExists, true
		}

		return ErrNotDefined, true
	}
	file.Close()
	os.Remove(filename)

	return 0, false
}
