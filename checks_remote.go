package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

func GetRemoteChecks(targetUrl string, checksReq ChecksRequest) (cData []ChecksData, err error) {
	cData = make([]ChecksData, 0)
	//TODO: separate config
	//Default redirect policy limits the number of redirects and does not send credentials to other hosts
	client := &http.Client{
		Timeout: time.Duration(Config.Checks.Timeout) * time.Second,
	}

	var reqData []byte
	reqData, err = json.Marshal(checksReq)
	if err != nil {
		return cData, err
	}

	req, err := http.NewRequest("POST", targetUrl, bytes.NewBuffer(reqData))
	if err != nil {
		return cData, err
	}
	req.Header.Add("Content-Type", "application/json")

	if Config.Listen.WebAuth.Enable {
		req.SetBasicAuth(Config.Listen.WebAuth.User, Config.Listen.WebAuth.Password)
	}

	resp, err := client.Do(req)

	if resp != nil {
		defer resp.Body.Close()
	}

	if err != nil {
		return cData, err
	}

	if !(resp.StatusCode >= 200 && resp.StatusCode <= 299) {
		return cData, fmt.Errorf("Response status: %v", resp.StatusCode)
	}

	var body []byte
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return cData, err
	}
	err = json.Unmarshal(body, &cData)
	if err != nil {
		return cData, err
	}

	return cData, nil
}
